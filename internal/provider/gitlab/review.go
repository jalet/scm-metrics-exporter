package gitlab

import (
	"slices"

	"github.com/jalet/scm-metrics-exporter/internal/provider"
)

// openMR is the part of a GitLab merge request that the open-MR counts read.
type openMR struct {
	ProjectID int64 `json:"project_id"`
	Author    struct {
		Username string `json:"username"`
	} `json:"author"`
	Labels []string `json:"labels"`
}

// reviewClassifier assigns an open merge request to a configured author and class label.
type reviewClassifier struct {
	authors []string
	labels  []string
	classes []string
}

// newReviewClassifier returns nil when no authors are configured, which turns review items off.
func newReviewClassifier(authors, labels []string) *reviewClassifier {
	if len(authors) == 0 {
		return nil
	}
	return &reviewClassifier{
		authors: slices.Clone(authors),
		labels:  slices.Clone(labels),
		classes: append(slices.Clone(labels), provider.ReviewLabelNone),
	}
}

// classify returns the first configured label mr carries, or ok=false when its author is not counted.
func (c *reviewClassifier) classify(mr openMR) (label string, ok bool) {
	if !slices.Contains(c.authors, mr.Author.Username) {
		return "", false
	}
	for _, l := range c.labels {
		if slices.Contains(mr.Labels, l) {
			return l, true
		}
	}
	return provider.ReviewLabelNone, true
}

// stats lists every configured author and class, zeros included, so a repo's series set is fixed.
func (c *reviewClassifier) stats(tally map[string]map[string]int) []provider.ReviewItemStat {
	if c == nil {
		return nil
	}
	full := make(map[string]map[string]int, len(c.authors))
	for _, a := range c.authors {
		full[a] = make(map[string]int, len(c.classes))
		for _, l := range c.classes {
			full[a][l] = tally[a][l]
		}
	}
	return provider.ReviewItemStatsFromTally(full)
}

// mrTally counts one project's open merge requests, and by author and class when review items are on.
type mrTally struct {
	open   int
	review map[string]map[string]int
}

func (t *mrTally) add(mr openMR, c *reviewClassifier) {
	t.open++
	if c == nil {
		return
	}
	label, ok := c.classify(mr)
	if !ok {
		return
	}
	if t.review == nil {
		t.review = make(map[string]map[string]int, len(c.authors))
	}
	if t.review[mr.Author.Username] == nil {
		t.review[mr.Author.Username] = make(map[string]int, len(c.classes))
	}
	t.review[mr.Author.Username][label]++
}
