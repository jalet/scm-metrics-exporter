package gitlab

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/jalet/scm-metrics-exporter/internal/provider"
)

var (
	testReviewAuthors = []string{"renovate-bot"}
	testReviewLabels  = []string{"dep:security", "dep:high", "dep:medium", "dep:low"}
)

// reviewMRsJSON holds three renovate-bot MRs (security beats low, then low, then unlabelled) and one by another author.
const reviewMRsJSON = `[
	{"project_id":10,"author":{"username":"renovate-bot"},"labels":["dep:low","dep:security"]},
	{"project_id":10,"author":{"username":"renovate-bot"},"labels":["dependencies","dep:low"]},
	{"project_id":10,"author":{"username":"renovate-bot"},"labels":[]},
	{"project_id":10,"author":{"username":"alice"},"labels":["dep:high"]}
]`

func reviewStats(security, high, medium, low, none int) []provider.ReviewItemStat {
	return []provider.ReviewItemStat{
		{Author: "renovate-bot", Label: "dep:high", Count: high},
		{Author: "renovate-bot", Label: "dep:low", Count: low},
		{Author: "renovate-bot", Label: "dep:medium", Count: medium},
		{Author: "renovate-bot", Label: "dep:security", Count: security},
		{Author: "renovate-bot", Label: provider.ReviewLabelNone, Count: none},
	}
}

func TestReviewClassifierClassify(t *testing.T) {
	c := newReviewClassifier(testReviewAuthors, testReviewLabels)
	tests := []struct {
		name       string
		giveAuthor string
		giveLabels []string
		wantLabel  string
		wantOK     bool
	}{
		{name: "first listed label wins", giveAuthor: "renovate-bot", giveLabels: []string{"dep:low", "dep:security"}, wantLabel: "dep:security", wantOK: true},
		{name: "other labels ignored", giveAuthor: "renovate-bot", giveLabels: []string{"dependencies", "dep:medium"}, wantLabel: "dep:medium", wantOK: true},
		{name: "no class label", giveAuthor: "renovate-bot", giveLabels: []string{"dependencies"}, wantLabel: provider.ReviewLabelNone, wantOK: true},
		{name: "labels match exactly", giveAuthor: "renovate-bot", giveLabels: []string{"DEP:LOW"}, wantLabel: provider.ReviewLabelNone, wantOK: true},
		{name: "author not counted", giveAuthor: "alice", giveLabels: []string{"dep:high"}, wantOK: false},
		{name: "no author", giveLabels: []string{"dep:high"}, wantOK: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mr := openMR{Labels: tt.giveLabels}
			mr.Author.Username = tt.giveAuthor
			gotLabel, gotOK := c.classify(mr)
			if gotLabel != tt.wantLabel || gotOK != tt.wantOK {
				t.Errorf("classify = (%q, %v), want (%q, %v)", gotLabel, gotOK, tt.wantLabel, tt.wantOK)
			}
		})
	}
}

func TestReviewClassifierStats(t *testing.T) {
	tests := []struct {
		name        string
		giveAuthors []string
		giveTally   map[string]map[string]int
		want        []provider.ReviewItemStat
	}{
		{name: "off without authors", giveTally: map[string]map[string]int{"renovate-bot": {"dep:low": 2}}},
		{name: "zeros for an empty project", giveAuthors: testReviewAuthors, want: reviewStats(0, 0, 0, 0, 0)},
		{
			name:        "counts and zeros",
			giveAuthors: testReviewAuthors,
			giveTally:   map[string]map[string]int{"renovate-bot": {"dep:low": 2, provider.ReviewLabelNone: 1}},
			want:        reviewStats(0, 0, 0, 2, 1),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := newReviewClassifier(tt.giveAuthors, testReviewLabels).stats(tt.giveTally)
			if diff := cmp.Diff(tt.want, got); diff != "" {
				t.Errorf("stats mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestSnapshotRepoReviewItems(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == graphqlPath:
			query, _ := readGraphQL(t, r)
			if strings.Contains(query, "ProjectPosture") {
				_, _ = w.Write([]byte(projectPostureJSON))
				return
			}
			_, _ = w.Write([]byte(`{"data":{"project":{"vulnerabilities":{"pageInfo":{"hasNextPage":false},"nodes":[]}}}}`))
		case r.Method == http.MethodGet && r.URL.EscapedPath() == "/api/v4/projects/acme%2Fsvc/merge_requests":
			_, _ = w.Write([]byte(reviewMRsJSON))
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.EscapedPath())
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	opts := Options{ReviewAuthors: testReviewAuthors, ReviewLabels: testReviewLabels}
	got, err := mustNewProvider(t, srv, opts).SnapshotRepo(context.Background(), "acme", "acme/svc")
	if err != nil {
		t.Fatalf("SnapshotRepo: %v", err)
	}
	if got.Repos[0].OpenReviewItems != 4 {
		t.Errorf("OpenReviewItems = %d, want 4 (every author)", got.Repos[0].OpenReviewItems)
	}
	if diff := cmp.Diff(reviewStats(1, 0, 0, 1, 1), got.Repos[0].ReviewItems); diff != "" {
		t.Errorf("ReviewItems mismatch (-want +got):\n%s", diff)
	}
}

func TestSnapshotRepoReviewItemsOmittedWhenMRsFail(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == graphqlPath:
			query, _ := readGraphQL(t, r)
			if strings.Contains(query, "ProjectPosture") {
				_, _ = w.Write([]byte(projectPostureJSON))
				return
			}
			_, _ = w.Write([]byte(`{"data":{"project":{"vulnerabilities":{"pageInfo":{"hasNextPage":false},"nodes":[]}}}}`))
		case strings.Contains(r.URL.Path, "/merge_requests"):
			http.Error(w, "boom", http.StatusInternalServerError)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	opts := Options{ReviewAuthors: testReviewAuthors, ReviewLabels: testReviewLabels}
	got, err := mustNewProvider(t, srv, opts).SnapshotRepo(context.Background(), "acme", "acme/svc")
	if err != nil {
		t.Fatalf("SnapshotRepo: %v", err)
	}
	if got.Repos[0].ReviewItems != nil {
		t.Errorf("ReviewItems = %+v, want nil when the MR fetch failed", got.Repos[0].ReviewItems)
	}
	if diff := cmp.Diff([]provider.SourceError{{Source: provider.SourceREST}}, got.SourceErrors); diff != "" {
		t.Errorf("SourceErrors mismatch (-want +got):\n%s", diff)
	}
}

func TestSnapshotGroupReviewItems(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == projectsPath:
			_, _ = w.Write([]byte(`[{"id":10,"path_with_namespace":"testgroup/alpha"},{"id":11,"path_with_namespace":"testgroup/beta"}]`))
		case r.Method == http.MethodGet && r.URL.Path == mrsPath:
			_, _ = w.Write([]byte(reviewMRsJSON))
		case r.Method == http.MethodPost && r.URL.Path == graphqlPath:
			query, _ := readGraphQL(t, r)
			if isPostureQuery(query) {
				_, _ = w.Write([]byte(emptyPostureBody))
				return
			}
			_, _ = w.Write([]byte(`{"data":{"group":{"vulnerabilities":{"pageInfo":{"hasNextPage":false,"endCursor":""},"nodes":[]}}}}`))
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	opts := Options{ReviewAuthors: testReviewAuthors, ReviewLabels: testReviewLabels}
	got, err := mustNewProvider(t, srv, opts).Snapshot(context.Background(), "testgroup")
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	want := []provider.RepoMetrics{
		{Name: "testgroup/alpha", OpenReviewItems: 4, ReviewItems: reviewStats(1, 0, 0, 1, 1)},
		{Name: "testgroup/beta", ReviewItems: reviewStats(0, 0, 0, 0, 0)},
	}
	if diff := cmp.Diff(want, got.Repos); diff != "" {
		t.Errorf("repos mismatch (-want +got):\n%s", diff)
	}
}
