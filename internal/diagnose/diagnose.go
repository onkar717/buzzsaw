// Package diagnose ranks minute sinks, finds waste and emits recommendations.
// It is deterministic: the same history always yields the same output, with no
// agent or model in the loop.
package diagnose

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/hivecommons/buzzsaw/internal/ci"
	"github.com/hivecommons/buzzsaw/internal/measure"
	"github.com/hivecommons/buzzsaw/internal/recommend"
	"github.com/hivecommons/buzzsaw/internal/stats"
	"github.com/hivecommons/buzzsaw/internal/waste"
)

// Thresholds. Each is a named constant so behavior is explicit and testable.
const (
	DefaultReplayPRs  = 200
	DefaultMinSamples = 5
	topSinkCount      = 10
	minSavingPerHead  = 0.1
	imbalanceRatio    = 1.5
	minShards         = 3
	cancelShareThresh = 0.10
	minCancelPerHead  = 0.5
	cancelRecoverable = 0.5
	rerunShareThresh  = 0.10
	wasteShareThresh  = 0.05
	retryHeadsPerPR   = 1.5
	targetHeadsPerPR  = 1.25
	fileWorkers       = 8
	decimals          = 2
)

// Options tune diagnose.
type Options struct {
	ReplayPRs  int // last N merged PRs used for docs-only analysis and replay
	MinSamples int // minimum observations before a rule fires
	IsDocPath  func(path string) bool
}

func (o Options) withDefaults() Options {
	if o.ReplayPRs <= 0 {
		o.ReplayPRs = DefaultReplayPRs
	}
	if o.MinSamples <= 0 {
		o.MinSamples = DefaultMinSamples
	}
	if o.IsDocPath == nil {
		o.IsDocPath = IsDocPath
	}
	return o
}

// SinkShare is a ranked minute sink.
type SinkShare struct {
	Name           string  `json:"name"`
	Kind           string  `json:"kind"` // workflow | job
	MinutesPerHead float64 `json:"minutes_per_head"`
	Share          float64 `json:"share_of_total"`
}

// Diagnosis is the diagnose output and HTTP/JSON contract.
type Diagnosis struct {
	SchemaVersion   string                     `json:"schema_version"`
	Backend         string                     `json:"backend"`
	Repo            string                     `json:"repo"`
	Since           time.Time                  `json:"since,omitempty"`
	Until           time.Time                  `json:"until,omitempty"`
	Heads           int                        `json:"heads"`
	MinutesPerHead  float64                    `json:"minutes_per_head_mean"`
	Sinks           []SinkShare                `json:"sinks"`
	Waste           waste.Table                `json:"waste"`
	Recommendations []recommend.Recommendation `json:"recommendations"`
}

var (
	matrixSuffix = regexp.MustCompile(`\s*\([^)]*\)\s*$`)
	shardSuffix  = regexp.MustCompile(`(?i)[\s_-]*(shard[\s_-]*)?\d+(/\d+)?$`)
)

// Normalize strips matrix parameters and shard numbers from a job name.
func Normalize(name string) string {
	n := strings.TrimSpace(matrixSuffix.ReplaceAllString(name, ""))
	n = strings.TrimSpace(shardSuffix.ReplaceAllString(n, ""))
	if n == "" {
		return name
	}
	return n
}

var docExts = map[string]bool{".md": true, ".mdx": true, ".rst": true, ".txt": true, ".adoc": true}

var docPrefixes = []string{"docs/", "doc/", ".github/ISSUE_TEMPLATE/", ".github/PULL_REQUEST_TEMPLATE"}

// IsDocPath reports whether a changed path is documentation only.
func IsDocPath(p string) bool {
	for _, pre := range docPrefixes {
		if strings.HasPrefix(p, pre) {
			return true
		}
	}
	if i := strings.LastIndex(p, "."); i >= 0 && docExts[strings.ToLower(p[i:])] {
		return true
	}
	switch p {
	case "LICENSE", "NOTICE", "CODEOWNERS", "CHANGELOG":
		return true
	}
	return false
}

// Diagnose analyses runs. rep must be measure.Compute over the same runs.
func Diagnose(ctx context.Context, ad ci.Adapter, runs []ci.Run, rep measure.Report, opts Options) (Diagnosis, error) {
	opts = opts.withDefaults()
	d := Diagnosis{SchemaVersion: recommend.SchemaVersion, Backend: ad.Name(), Repo: ad.Repo(), Since: rep.Since, Until: rep.Until, Heads: rep.Heads, MinutesPerHead: rep.MinutesPerHead, Recommendations: []recommend.Recommendation{}}
	d.Sinks = rankSinks(rep)
	d.Waste = waste.Classify(ad.Repo(), ad.Name(), runs)
	if rep.Heads == 0 {
		return d, nil
	}
	a := &analysis{repo: ad.Repo(), runs: runs, rep: rep, opts: opts, waste: d.Waste}
	var err error
	if a.docs, err = docOnlyHeads(ctx, ad, runs, opts); err != nil {
		return d, err
	}
	var recs []recommend.Recommendation
	recs = append(recs, a.docsOnlySkip()...)
	recs = append(recs, a.duplicateLanes()...)
	recs = append(recs, a.shardImbalance()...)
	recs = append(recs, a.cancelledWaste()...)
	recs = append(recs, a.highRerunRate()...)
	recs = append(recs, a.retryInflated()...)
	recs = append(recs, a.wasteClasses()...)
	sort.SliceStable(recs, func(i, j int) bool {
		si, sj := recs[i].EstMinutesSaved.Value, recs[j].EstMinutesSaved.Value
		if si != sj {
			return si > sj
		}
		return recs[i].ID < recs[j].ID
	})
	if recs != nil {
		d.Recommendations = recs
	}
	return d, nil
}

func rankSinks(rep measure.Report) []SinkShare {
	var out []SinkShare
	total := rep.TotalMinutes
	add := func(list []measure.Sink, kind string) {
		for i, s := range list {
			if i >= topSinkCount {
				break
			}
			name := s.Name
			if kind == "job" {
				name = s.Workflow + " / " + s.Name
			}
			share := 0.0
			if total > 0 {
				share = stats.Round(s.TotalMinutes/total, 4)
			}
			out = append(out, SinkShare{Name: name, Kind: kind, MinutesPerHead: s.MinutesPerHead, Share: share})
		}
	}
	add(rep.Workflows, "workflow")
	add(rep.JobSinks, "job")
	return out
}

// docInfo holds the docs-only analysis set.
type docInfo struct {
	prsChecked int
	docPRs     map[int]bool
	headPR     map[string]int
}

// docOnlyHeads classifies the last N merged PRs as docs-only or not.
func docOnlyHeads(ctx context.Context, ad ci.Adapter, runs []ci.Run, opts Options) (docInfo, error) {
	info := docInfo{docPRs: map[int]bool{}, headPR: map[string]int{}}
	latest := map[int]time.Time{}
	for _, r := range runs {
		for _, p := range r.PRs {
			info.headPR[r.HeadSHA] = p.Number
			if r.CreatedAt.After(latest[p.Number]) {
				latest[p.Number] = r.CreatedAt
			}
		}
	}
	nums := make([]int, 0, len(latest))
	for n := range latest {
		nums = append(nums, n)
	}
	if len(nums) == 0 {
		return info, nil
	}
	merged, err := measure.MergedSet(ctx, nums, ad)
	if err != nil {
		return info, err
	}
	var mergedNums []int
	for _, n := range nums {
		if merged[n] {
			mergedNums = append(mergedNums, n)
		}
	}
	sort.Slice(mergedNums, func(i, j int) bool {
		a, b := mergedNums[i], mergedNums[j]
		if !latest[a].Equal(latest[b]) {
			return latest[a].After(latest[b])
		}
		return a > b
	})
	if len(mergedNums) > opts.ReplayPRs {
		mergedNums = mergedNums[:opts.ReplayPRs]
	}
	info.prsChecked = len(mergedNums)

	var mu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, fileWorkers)
	var firstErr error
	for _, n := range mergedNums {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			files, err := ad.PullRequestFiles(ctx, n)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				if firstErr == nil {
					firstErr = fmt.Errorf("files for PR %d: %w", n, err)
				}
				return
			}
			only := len(files) > 0
			for _, f := range files {
				if !opts.IsDocPath(f) {
					only = false
					break
				}
			}
			info.docPRs[n] = only
		}()
	}
	wg.Wait()
	// Restrict headPR to PRs that were analysed.
	analysed := map[int]bool{}
	for _, n := range mergedNums {
		analysed[n] = true
	}
	for h, n := range info.headPR {
		if !analysed[n] {
			delete(info.headPR, h)
		}
	}
	return info, firstErr
}

type analysis struct {
	repo  string
	runs  []ci.Run
	rep   measure.Report
	opts  Options
	docs  docInfo
	waste waste.Table
}

func (a *analysis) heads() float64 { return float64(a.rep.Heads) }

func (a *analysis) base(rule, title string, t recommend.Target) recommend.Recommendation {
	return recommend.Recommendation{
		ID:             recommend.ID(a.repo, rule, t),
		Rule:           rule,
		Title:          title,
		Labels:         []string{recommend.BaseLabel, "ci-cost", rule},
		ProposedChange: recommend.ProposedChange{Target: t},
		SafetyCheck:    recommend.SafetyCheck{Replay: recommend.Replay{Violations: []string{}}},
	}
}

func notApplicable(detail string) recommend.Replay {
	return recommend.Replay{Status: recommend.ReplayNotApplicable, Violations: []string{}, Detail: detail}
}

func metric(name string, v float64, unit string) recommend.Metric {
	return recommend.Metric{Name: name, Value: stats.Round(v, decimals), Unit: unit}
}

func round(v float64) float64 { return stats.Round(v, decimals) }
