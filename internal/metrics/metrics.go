// Package metrics is the single OpenTelemetry instrumentation surface. The
// exporter backend (Prometheus, OTLP, or console) is selected at runtime by the
// contrib autoexport package from the OTEL_METRICS_EXPORTER environment variable,
// so the same code path serves every backend.
//
// The package depends only on provider.Snapshot and the SnapshotSource interface,
// never on a concrete provider, so adding a provider requires no change here. The
// three gauges are observed from the collector cache inside a single callback; the
// scrape-error counter is a synchronous instrument incremented from outside the
// callback via the returned ScrapeErrorRecorder.
package metrics

import (
	"context"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"go.opentelemetry.io/contrib/exporters/autoexport"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"

	"github.com/jalet/scm-metrics-exporter/internal/provider"
)

const (
	meterName = "github.com/jalet/scm-metrics-exporter"
	// serviceName is the default service.name resource attribute (surfaced as
	// target_info{service_name=...}); OTEL_SERVICE_NAME overrides it.
	serviceName = "scm-metrics-exporter"
)

// Instrument names (provider-neutral; no github.* prefix).
const (
	metricReviewItemsOpen    = "scm.review_items.open"
	metricReviewItemsOpenBy  = "scm.review_items.open_by"
	metricSecurityFindings   = "scm.security_findings.open"
	metricRateLimitRemaining = "scm.api.rate_limit_remaining"
	metricScrapeErrors       = "scm.exporter.scrape_errors"
	metricRepoInfo           = "scm.repo.info"
	metricWorkflowRuns       = "scm.workflow_runs.recent"
	metricFindingsByState    = "scm.findings.by_state"
	metricRemediationBucket  = "scm.finding_remediation_seconds.bucket"
	metricRemediationSum     = "scm.finding_remediation_seconds.sum"
	metricRemediationCount   = "scm.finding_remediation_seconds.count"
	metricOpenAgeBucket      = "scm.finding_open_age_seconds.bucket"
	metricOpenAgeSum         = "scm.finding_open_age_seconds.sum"
	metricOpenAgeCount       = "scm.finding_open_age_seconds.count"
)

// Metric attribute keys.
const (
	attrProvider              = "provider"
	attrRepo                  = "repo"
	attrSeverity              = "severity"
	attrCategory              = "category"
	attrResource              = "resource"
	attrSource                = "source"
	attrEcosystem             = "ecosystem"
	attrTool                  = "tool"
	attrVisibility            = "visibility"
	attrArchived              = "archived"
	attrBranchProtected       = "branch_protected"
	attrDependabotEnabled     = "dependabot_enabled"
	attrSecretScanningEnabled = "secret_scanning_enabled"
	attrWorkflow              = "workflow"
	attrConclusion            = "conclusion"
	attrState                 = "state"
	attrLE                    = "le"
	attrResolution            = "resolution"
	attrAuthor                = "author"
	attrLabel                 = "label"
)

// SnapshotSource is the read side of the collector cache that the metrics callback
// observes on every scrape or push. The collector implements it.
type SnapshotSource interface {
	// ProviderNames returns the configured provider names, in a stable order.
	ProviderNames() []string
	// Latest returns the most recent snapshot for a provider, or ok=false if none
	// has been polled yet.
	Latest(name string) (provider.Snapshot, bool)
}

// RemediationReader supplies the cumulative remediation histogram for emission as monotonic
// counters. It is optional: pass nil to Setup to disable the histogram instruments.
type RemediationReader interface {
	Remediation(ctx context.Context) ([]provider.RemediationSeries, error)
}

// ScrapeErrorRecorder increments the scm.exporter.scrape_errors counter for a
// provider and source. An empty source records a provider-level (whole-poll)
// failure. It is safe for concurrent use and must be called OUTSIDE the
// observable-gauge callback (synchronous instruments only).
type ScrapeErrorRecorder func(providerName, source string)

// Dimensions selects optional finding labels. Ecosystem and Tool apply to
// scm.security_findings.open; Severity applies to the remediation histogram (via the
// recorded scope). They default off because each multiplies the series cardinality.
type Dimensions struct {
	Ecosystem bool
	Tool      bool
	Severity  bool
}

// Setup builds the metric reader from OTEL_METRICS_EXPORTER via autoexport, wires a
// MeterProvider, registers the instruments and the observing callback, and returns
// the provider plus the scrape-error recorder. The caller owns shutdown: call
// MeterProvider.Shutdown, which also flushes a periodic (OTLP/console) reader and
// stops the Prometheus HTTP server that autoexport manages.
//
// In Prometheus mode autoexport serves /metrics itself on
// OTEL_EXPORTER_PROMETHEUS_HOST:PORT (default localhost:9464); set the host to
// 0.0.0.0 in a container. Do not stand up a separate HTTP server.
//
// version stamps both the instrumentation scope (otel_scope_version label /
// OTLP scope version) and the resource service.version (target_info /
// resource). It also sets service.name so target_info reports
// "scm-metrics-exporter" instead of the default "unknown_service:exporter".
// OTEL_SERVICE_NAME and OTEL_RESOURCE_ATTRIBUTES override the resource defaults.
// Pass the build version; an empty string is valid. dims selects optional finding labels.
// remediation is optional: pass nil to disable the remediation histogram instruments.
func Setup(ctx context.Context, src SnapshotSource, version string, dims Dimensions, remediation RemediationReader) (*sdkmetric.MeterProvider, ScrapeErrorRecorder, error) {
	reader, err := autoexport.NewMetricReader(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("metrics: create reader: %w", err)
	}

	// WithFromEnv is applied last so OTEL_SERVICE_NAME / OTEL_RESOURCE_ATTRIBUTES
	// win over the built-in defaults; no builtin unknown_service fallback is used.
	res, err := resource.New(ctx,
		resource.WithTelemetrySDK(),
		resource.WithAttributes(
			attribute.String("service.name", serviceName),
			attribute.String("service.version", version),
		),
		resource.WithFromEnv(),
	)
	if err != nil {
		return nil, nil, fmt.Errorf("metrics: build resource: %w", err)
	}

	mp := sdkmetric.NewMeterProvider(
		sdkmetric.WithReader(reader),
		sdkmetric.WithResource(res),
	)
	otel.SetMeterProvider(mp)

	record, err := register(mp.Meter(meterName, metric.WithInstrumentationVersion(version)), src, dims, remediation, time.Now)
	if err != nil {
		_ = mp.Shutdown(ctx)
		return nil, nil, err
	}
	return mp, record, nil
}

// register creates the instruments, registers the gauge callback (and, when remediation
// is non-nil, the remediation counters and their own callback), and returns a recorder
// for the synchronous counter. It is separated from Setup so tests can drive it with a
// ManualReader-backed meter.
func register(meter metric.Meter, src SnapshotSource, dims Dimensions, remediation RemediationReader, now func() time.Time) (ScrapeErrorRecorder, error) {
	reviewItems, err := meter.Int64ObservableGauge(metricReviewItemsOpen,
		metric.WithDescription("Open review items (pull or merge requests) per repository."))
	if err != nil {
		return nil, fmt.Errorf("metrics: gauge %s: %w", metricReviewItemsOpen, err)
	}
	reviewItemsBy, err := meter.Int64ObservableGauge(metricReviewItemsOpenBy,
		metric.WithDescription("Open review items per repository, by configured author and class label."))
	if err != nil {
		return nil, fmt.Errorf("metrics: gauge %s: %w", metricReviewItemsOpenBy, err)
	}
	findings, err := meter.Int64ObservableGauge(metricSecurityFindings,
		metric.WithDescription("Open security findings per repository, by severity and category."))
	if err != nil {
		return nil, fmt.Errorf("metrics: gauge %s: %w", metricSecurityFindings, err)
	}
	rateLimit, err := meter.Int64ObservableGauge(metricRateLimitRemaining,
		metric.WithDescription("Remaining API rate-limit quota per provider resource."))
	if err != nil {
		return nil, fmt.Errorf("metrics: gauge %s: %w", metricRateLimitRemaining, err)
	}
	repoInfo, err := meter.Int64ObservableGauge(metricRepoInfo,
		metric.WithDescription("Repository security posture (constant 1); the posture is carried on the labels."))
	if err != nil {
		return nil, fmt.Errorf("metrics: gauge %s: %w", metricRepoInfo, err)
	}
	workflowRuns, err := meter.Int64ObservableGauge(metricWorkflowRuns,
		metric.WithDescription("Recent CI workflow runs per repository, by workflow and conclusion, within the lookback window."))
	if err != nil {
		return nil, fmt.Errorf("metrics: gauge %s: %w", metricWorkflowRuns, err)
	}
	byState, err := meter.Int64ObservableGauge(metricFindingsByState,
		metric.WithDescription("Point-in-time finding count per repository, by category and lifecycle state."))
	if err != nil {
		return nil, fmt.Errorf("metrics: gauge %s: %w", metricFindingsByState, err)
	}
	openAgeBucket, err := meter.Int64ObservableGauge(metricOpenAgeBucket,
		metric.WithDescription("Open findings with age <= le seconds, per repository and category (point-in-time gauge histogram, cumulative from below)."))
	if err != nil {
		return nil, fmt.Errorf("metrics: gauge %s: %w", metricOpenAgeBucket, err)
	}
	openAgeSum, err := meter.Float64ObservableGauge(metricOpenAgeSum,
		metric.WithDescription("Total open age in seconds per repository and category (mean open age = sum / count)."))
	if err != nil {
		return nil, fmt.Errorf("metrics: gauge %s: %w", metricOpenAgeSum, err)
	}
	openAgeCount, err := meter.Int64ObservableGauge(metricOpenAgeCount,
		metric.WithDescription("Total open findings per repository and category (denominator for the open-age histogram)."))
	if err != nil {
		return nil, fmt.Errorf("metrics: gauge %s: %w", metricOpenAgeCount, err)
	}
	scrapeErrors, err := meter.Int64Counter(metricScrapeErrors,
		metric.WithDescription("Provider scrape errors, by source."))
	if err != nil {
		return nil, fmt.Errorf("metrics: counter %s: %w", metricScrapeErrors, err)
	}

	callback := func(_ context.Context, o metric.Observer) error {
		obsTime := now()
		g := gauges{reviewItems, reviewItemsBy, findings, rateLimit, repoInfo, workflowRuns, byState, openAgeBucket, openAgeSum, openAgeCount}
		for _, name := range src.ProviderNames() {
			snap, ok := src.Latest(name)
			if !ok {
				continue
			}
			observeSnapshot(o, name, snap, g, dims, obsTime)
		}
		return nil
	}
	if _, err := meter.RegisterCallback(callback, reviewItems, reviewItemsBy, findings, rateLimit, repoInfo, workflowRuns, byState, openAgeBucket, openAgeSum, openAgeCount); err != nil {
		return nil, fmt.Errorf("metrics: register callback: %w", err)
	}

	if remediation != nil {
		bucket, err := meter.Int64ObservableCounter(metricRemediationBucket,
			metric.WithDescription("Cumulative remediated findings with resolution time <= le seconds."))
		if err != nil {
			return nil, fmt.Errorf("metrics: counter %s: %w", metricRemediationBucket, err)
		}
		sum, err := meter.Float64ObservableCounter(metricRemediationSum,
			metric.WithDescription("Cumulative sum of remediation times in seconds."))
		if err != nil {
			return nil, fmt.Errorf("metrics: counter %s: %w", metricRemediationSum, err)
		}
		count, err := meter.Int64ObservableCounter(metricRemediationCount,
			metric.WithDescription("Cumulative count of remediated findings."))
		if err != nil {
			return nil, fmt.Errorf("metrics: counter %s: %w", metricRemediationCount, err)
		}
		remCallback := func(ctx context.Context, o metric.Observer) error {
			series, err := remediation.Remediation(ctx)
			if err != nil {
				return err
			}
			for _, s := range series {
				base := []attribute.KeyValue{
					attribute.String(attrProvider, s.Provider),
					attribute.String(attrRepo, s.Repo),
					attribute.String(attrCategory, s.Category),
					attribute.String(attrResolution, s.Resolution),
				}
				// The severity label is emitted only when the recorded scope carried one
				// (the severity finding-dimension was enabled at record time).
				if s.Severity != "" {
					base = append(base, attribute.String(attrSeverity, s.Severity))
				}
				for _, b := range s.Buckets {
					o.ObserveInt64(bucket, b.Count, metric.WithAttributes(append(base, attribute.String(attrLE, formatLE(b.LE)))...))
				}
				o.ObserveFloat64(sum, s.Sum, metric.WithAttributes(base...))
				o.ObserveInt64(count, s.Count, metric.WithAttributes(base...))
			}
			return nil
		}
		if _, err := meter.RegisterCallback(remCallback, bucket, sum, count); err != nil {
			return nil, fmt.Errorf("metrics: register remediation callback: %w", err)
		}
	}

	record := func(providerName, source string) {
		attrs := []attribute.KeyValue{attribute.String(attrProvider, providerName)}
		if source != "" {
			attrs = append(attrs, attribute.String(attrSource, source))
		}
		scrapeErrors.Add(context.Background(), 1, metric.WithAttributes(attrs...))
	}
	return record, nil
}

// findingKey aggregates findings for the security-findings gauge. ecosystem and tool are
// left empty unless the corresponding dimension is enabled, so the default output keeps
// exactly the severity+category label set.
type findingKey struct {
	severity, category, ecosystem, tool string
}

// gauges bundles the observable gauges so observeSnapshot takes one parameter instead of a
// long positional list.
type gauges struct {
	reviewItems   metric.Int64ObservableGauge
	reviewItemsBy metric.Int64ObservableGauge
	findings      metric.Int64ObservableGauge
	rateLimit     metric.Int64ObservableGauge
	repoInfo      metric.Int64ObservableGauge
	workflowRuns  metric.Int64ObservableGauge
	byState       metric.Int64ObservableGauge
	openAgeBucket metric.Int64ObservableGauge
	openAgeSum    metric.Float64ObservableGauge
	openAgeCount  metric.Int64ObservableGauge
}

// observeSnapshot emits the per-provider gauges for one snapshot. dims selects the
// optional ecosystem/tool finding labels; now is the observation time used to age open
// findings for the open-age histogram.
func observeSnapshot(o metric.Observer, name string, snap provider.Snapshot, g gauges, dims Dimensions, now time.Time) {
	for _, repo := range snap.Repos {
		o.ObserveInt64(g.reviewItems, int64(repo.OpenReviewItems),
			metric.WithAttributes(
				attribute.String(attrProvider, name),
				attribute.String(attrRepo, repo.Name),
			))

		if p := repo.Posture; p != nil {
			o.ObserveInt64(g.repoInfo, 1, metric.WithAttributes(
				attribute.String(attrProvider, name),
				attribute.String(attrRepo, repo.Name),
				attribute.String(attrVisibility, p.Visibility),
				attribute.String(attrArchived, strconv.FormatBool(p.Archived)),
				attribute.String(attrBranchProtected, strconv.FormatBool(p.BranchProtected)),
				attribute.String(attrDependabotEnabled, strconv.FormatBool(p.DependabotEnabled)),
				attribute.String(attrSecretScanningEnabled, strconv.FormatBool(p.SecretScanningEnabled)),
			))
		}

		counts := make(map[findingKey]int64, len(repo.Findings))
		for _, f := range repo.Findings {
			k := findingKey{severity: f.Severity, category: f.Category}
			if dims.Ecosystem {
				k.ecosystem = f.Ecosystem
			}
			if dims.Tool {
				k.tool = f.Tool
			}
			counts[k]++
		}
		for key, count := range counts {
			attrs := []attribute.KeyValue{
				attribute.String(attrProvider, name),
				attribute.String(attrRepo, repo.Name),
				attribute.String(attrSeverity, key.severity),
				attribute.String(attrCategory, key.category),
			}
			if key.ecosystem != "" {
				attrs = append(attrs, attribute.String(attrEcosystem, key.ecosystem))
			}
			if key.tool != "" {
				attrs = append(attrs, attribute.String(attrTool, key.tool))
			}
			o.ObserveInt64(g.findings, count, metric.WithAttributes(attrs...))
		}

		for _, wf := range repo.WorkflowRuns {
			o.ObserveInt64(g.workflowRuns, int64(wf.Count), metric.WithAttributes(
				attribute.String(attrProvider, name),
				attribute.String(attrRepo, repo.Name),
				attribute.String(attrWorkflow, wf.Workflow),
				attribute.String(attrConclusion, wf.Conclusion),
			))
		}

		for _, ri := range repo.ReviewItems {
			o.ObserveInt64(g.reviewItemsBy, int64(ri.Count), metric.WithAttributes(
				attribute.String(attrProvider, name),
				attribute.String(attrRepo, repo.Name),
				attribute.String(attrAuthor, ri.Author),
				attribute.String(attrLabel, ri.Label),
			))
		}

		stateCounts := map[string]int64{} // "category\x00state" -> n
		bump := func(category, state string) { stateCounts[category+"\x00"+state]++ }
		for _, f := range repo.Findings {
			bump(f.Category, provider.StateOpen)
		}
		for _, rf := range repo.ResolvedFindings {
			bump(rf.Category, rf.State)
		}
		for key, n := range stateCounts {
			parts := strings.SplitN(key, "\x00", 2)
			o.ObserveInt64(g.byState, n, metric.WithAttributes(
				attribute.String(attrProvider, name),
				attribute.String(attrRepo, repo.Name),
				attribute.String(attrCategory, parts[0]),
				attribute.String(attrState, parts[1]),
			))
		}

		observeOpenAge(o, name, repo, g, now)
	}

	for _, rl := range snap.RateLimits {
		o.ObserveInt64(g.rateLimit, rl.Remaining,
			metric.WithAttributes(
				attribute.String(attrProvider, name),
				attribute.String(attrResource, rl.Resource),
			))
	}
}

// openAgeAcc accumulates one category's open-age histogram: cumulative-from-below bucket
// counts over the shared bounds plus the +Inf overflow, the total count, and the age sum.
type openAgeAcc struct {
	buckets map[float64]int64
	inf     int64
	count   int64
	sum     float64
}

// observeOpenAge emits the point-in-time open-age gauge histogram for one repository, per
// finding category, aging each open finding against now. Findings with a zero CreatedAt are
// excluded (a provider time-parse fallback would otherwise land a bogus multi-decade age).
func observeOpenAge(o metric.Observer, name string, repo provider.RepoMetrics, g gauges, now time.Time) {
	byCategory := make(map[string]*openAgeAcc)
	for _, f := range repo.Findings {
		if f.CreatedAt.IsZero() {
			continue
		}
		acc := byCategory[f.Category]
		if acc == nil {
			acc = &openAgeAcc{buckets: make(map[float64]int64, len(provider.RemediationBucketBounds))}
			byCategory[f.Category] = acc
		}
		age := now.Sub(f.CreatedAt).Seconds()
		for _, le := range provider.RemediationBucketBounds {
			if age <= le {
				acc.buckets[le]++
			}
		}
		acc.inf++
		acc.count++
		acc.sum += age
	}

	for category, acc := range byCategory {
		base := []attribute.KeyValue{
			attribute.String(attrProvider, name),
			attribute.String(attrRepo, repo.Name),
			attribute.String(attrCategory, category),
		}
		for _, le := range provider.RemediationBucketBounds {
			o.ObserveInt64(g.openAgeBucket, acc.buckets[le],
				metric.WithAttributes(append(base, attribute.String(attrLE, formatLE(le)))...))
		}
		o.ObserveInt64(g.openAgeBucket, acc.inf,
			metric.WithAttributes(append(base, attribute.String(attrLE, formatLE(math.Inf(1))))...))
		o.ObserveInt64(g.openAgeCount, acc.count, metric.WithAttributes(base...))
		o.ObserveFloat64(g.openAgeSum, acc.sum, metric.WithAttributes(base...))
	}
}

// formatLE renders a remediation histogram bucket upper bound as the "le" metric label,
// following the Prometheus histogram convention of "+Inf" for the overflow bucket.
func formatLE(le float64) string {
	if math.IsInf(le, 1) {
		return "+Inf"
	}
	return strconv.FormatInt(int64(le), 10)
}
