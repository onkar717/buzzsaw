// Package ghactions implements ci.Adapter on the GitHub Actions REST API.
package ghactions

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hivecommons/buzzsaw/internal/ci"
)

const (
	perPage      = 100
	defaultPages = 50
	maxJobPages  = 10
	// apiPageCap is GitHub's 1000-result ceiling on the run list.
	apiPageCap     = 10
	fetchWorkers   = 12
	runsListEvent  = "pull_request"
	timeLayoutDate = time.RFC3339
	// JobBudgetEnv overrides how many uncached per-run job fetches one ListRuns may make.
	JobBudgetEnv     = "BUZZSAW_JOB_BUDGET"
	defaultJobBudget = 300
)

// jobBudget reads the per-refresh job-fetch budget; invalid values fall back to the default.
func jobBudget() int {
	if n, err := strconv.Atoi(os.Getenv(JobBudgetEnv)); err == nil && n >= 0 {
		return n
	}
	return defaultJobBudget
}

// Adapter reads Actions history for one repository.
type Adapter struct {
	repo  string
	api   API
	cache Cache
	// mem keeps completed-run jobs (immutable) across refreshes in a long-lived server.
	mem sync.Map
	// Estimated counts runs in the last ListRuns whose jobs came from run-level timing.
	Estimated atomic.Int64
}

// EstimatedRuns implements ci.TimingEstimator.
func (a *Adapter) EstimatedRuns() int { return int(a.Estimated.Load()) }

// New binds an adapter to repo ("owner/name"). A nil cache disables caching.
func New(repo string, api API, cache Cache) *Adapter {
	if cache == nil {
		cache = NopCache{}
	}
	return &Adapter{repo: repo, api: api, cache: cache}
}

// Name implements ci.Adapter.
func (a *Adapter) Name() string { return "github-actions" }

// Repo implements ci.Adapter.
func (a *Adapter) Repo() string { return a.repo }

type apiRun struct {
	ID         int64     `json:"id"`
	Name       string    `json:"name"`
	Conclusion string    `json:"conclusion"`
	HeadSHA    string    `json:"head_sha"`
	RunAttempt int       `json:"run_attempt"`
	CreatedAt  time.Time `json:"created_at"`
	StartedAt  time.Time `json:"run_started_at"`
	UpdatedAt  time.Time `json:"updated_at"`
	HeadBranch string    `json:"head_branch"`
	Event      string    `json:"event"`
	HeadRepo   struct {
		FullName string `json:"full_name"`
	} `json:"head_repository"`
	PullRequests []struct {
		Number int `json:"number"`
		Base   struct {
			Ref string `json:"ref"`
		} `json:"base"`
	} `json:"pull_requests"`
}

type apiJob struct {
	Labels      []string  `json:"labels"`
	Status      string    `json:"status"`
	CompletedAt time.Time `json:"completed_at"`
	StartedAt   time.Time `json:"started_at"`
	CreatedAt   time.Time `json:"created_at"`
	Conclusion  string    `json:"conclusion"`
	Name        string    `json:"name"`
}

// ListRuns implements ci.Adapter.
func (a *Adapter) ListRuns(ctx context.Context, q ci.Query) ([]ci.Run, error) {
	pages := q.MaxPages
	if pages <= 0 {
		pages = defaultPages
	}
	runs, err := a.listWindow(ctx, q.Since, q.Until, pages)
	if err != nil {
		return nil, err
	}
	runs = dedupeRuns(runs)

	out := make([]ci.Run, len(runs))
	errs := make([]error, len(runs))
	var wg sync.WaitGroup
	sem := make(chan struct{}, fetchWorkers)
	budget := int64(jobBudget())
	if q.JobBudget != nil {
		budget = int64(*q.JobBudget)
	}
	var spent atomic.Int64
	a.Estimated.Store(0)
	for i := range runs {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			jobs, ok := a.cachedJobs(runs[i].ID)
			if !ok {
				if spent.Add(1) > budget {
					// Over budget: approximate with run-level timing instead of a jobs call.
					a.Estimated.Add(1)
					jobs = runLevelJobs(runs[i])
				} else {
					var err error
					if jobs, err = a.jobs(ctx, runs[i].ID); err != nil {
						errs[i] = err
						return
					}
				}
			}
			out[i] = toRun(runs[i], jobs)
		}()
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return nil, err
		}
	}

	if err := a.attributePRs(ctx, out, runs, q); err != nil {
		return nil, err
	}
	if q.Branch == "" {
		return out, nil
	}
	var filtered []ci.Run
	for _, r := range out {
		for _, pr := range r.PRs {
			if pr.BaseRef == q.Branch {
				filtered = append(filtered, r)
				break
			}
		}
	}
	return filtered, nil
}

// listWindow pages the run list for [since, until]. GitHub serves at most
// apiPageCap pages (1000 runs) per query, newest first, so a busy window is
// silently truncated to its newest runs. When the reported total exceeds what
// was fetched, the window is bisected and each half listed on its own.
func (a *Adapter) listWindow(ctx context.Context, since, until time.Time, pages int) ([]apiRun, error) {
	rng := ""
	if !since.IsZero() || !until.IsZero() {
		lo, hi := "*", "*"
		if !since.IsZero() {
			lo = since.UTC().Format(timeLayoutDate)
		}
		if !until.IsZero() {
			hi = until.UTC().Format(timeLayoutDate)
		}
		rng = "&created=" + url.QueryEscape(lo+".."+hi)
	}
	var runs []apiRun
	total, fetched := 0, 0
	for page := 1; page <= min(pages, apiPageCap); page++ {
		var d struct {
			TotalCount   int      `json:"total_count"`
			WorkflowRuns []apiRun `json:"workflow_runs"`
		}
		path := fmt.Sprintf("repos/%s/actions/runs?event=%s&status=completed&per_page=%d&page=%d%s", a.repo, runsListEvent, perPage, page, rng)
		if err := a.api.Get(ctx, path, &d); err != nil {
			return nil, err
		}
		total = d.TotalCount
		fetched += len(d.WorkflowRuns)
		runs = append(runs, d.WorkflowRuns...)
		if len(d.WorkflowRuns) < perPage {
			break
		}
	}
	if pages >= apiPageCap && total > fetched && !since.IsZero() && !until.IsZero() && until.Sub(since) >= 2*time.Second {
		mid := since.Add(until.Sub(since) / 2).Truncate(time.Second)
		first, err := a.listWindow(ctx, since, mid, pages)
		if err != nil {
			return nil, err
		}
		second, err := a.listWindow(ctx, mid.Add(time.Second), until, pages)
		if err != nil {
			return nil, err
		}
		runs = append(runs, first...)
		runs = append(runs, second...)
	}
	return runs, nil
}

// dedupeRuns drops runs listed by two bisected windows (created is inclusive).
func dedupeRuns(runs []apiRun) []apiRun {
	seen := make(map[int64]bool, len(runs))
	var out []apiRun
	for _, r := range runs {
		if !seen[r.ID] {
			seen[r.ID] = true
			out = append(out, r)
		}
	}
	return out
}

func toRun(r apiRun, jobs []apiJob) ci.Run {
	run := ci.Run{ID: r.ID, Workflow: r.Name, Conclusion: r.Conclusion, HeadSHA: r.HeadSHA, Attempt: max(r.RunAttempt, 1), CreatedAt: r.CreatedAt, Event: r.Event}
	for _, p := range r.PullRequests {
		run.PRs = append(run.PRs, ci.PRRef{Number: p.Number, BaseRef: p.Base.Ref})
	}
	for _, j := range jobs {
		run.Jobs = append(run.Jobs, ci.Job{Name: j.Name, Conclusion: j.Conclusion, CreatedAt: j.CreatedAt, StartedAt: j.StartedAt, CompletedAt: j.CompletedAt, Status: j.Status, Labels: j.Labels})
	}
	return run
}

// runLevelJobs approximates a run as one job spanning its own start and last update.
// CreatedAt is left zero: a run has no runner queue time, so the job must not
// feed a queue sample (it would read as a measured 0 s).
func runLevelJobs(r apiRun) []apiJob {
	start := r.StartedAt
	if start.IsZero() {
		start = r.CreatedAt
	}
	if r.UpdatedAt.IsZero() || r.UpdatedAt.Before(start) {
		return nil
	}
	return []apiJob{{Name: "(run)", Conclusion: r.Conclusion, StartedAt: start, CompletedAt: r.UpdatedAt}}
}

// cachedJobs returns jobs for a completed run from memory or the disk cache.
func (a *Adapter) cachedJobs(runID int64) ([]apiJob, bool) {
	if v, ok := a.mem.Load(runID); ok {
		jobs, _ := v.([]apiJob)
		return jobs, true
	}
	var jobs []apiJob
	if a.cache.Load(fmt.Sprintf("jobs/%s/%d", a.repo, runID), &jobs) {
		a.mem.Store(runID, jobs)
		return jobs, true
	}
	return nil, false
}

// jobs fetches the jobs of a completed run, which are immutable and cached.
func (a *Adapter) jobs(ctx context.Context, runID int64) ([]apiJob, error) {
	key := fmt.Sprintf("jobs/%s/%d", a.repo, runID)
	var jobs []apiJob
	if a.cache.Load(key, &jobs) {
		return jobs, nil
	}
	for page := 1; page <= maxJobPages; page++ {
		var d struct {
			Jobs []apiJob `json:"jobs"`
		}
		if err := a.api.Get(ctx, fmt.Sprintf("repos/%s/actions/runs/%d/jobs?per_page=%d&page=%d", a.repo, runID, perPage, page), &d); err != nil {
			return nil, err
		}
		jobs = append(jobs, d.Jobs...)
		if len(d.Jobs) < perPage {
			break
		}
	}
	a.cache.Save(key, jobs)
	a.mem.Store(runID, jobs)
	return jobs, nil
}

// PullRequest implements ci.Adapter. Closed PRs are final and cached.
func (a *Adapter) PullRequest(ctx context.Context, number int) (ci.PullRequest, error) {
	key := fmt.Sprintf("pr/%s/%d", a.repo, number)
	var pr ci.PullRequest
	if a.cache.Load(key, &pr) {
		return pr, nil
	}
	var d struct {
		State    string     `json:"state"`
		MergedAt *time.Time `json:"merged_at"`
	}
	if err := a.api.Get(ctx, fmt.Sprintf("repos/%s/pulls/%d", a.repo, number), &d); err != nil {
		return pr, err
	}
	pr = ci.PullRequest{Number: number, Merged: d.MergedAt != nil}
	if d.State == "closed" {
		a.cache.Save(key, pr)
	}
	return pr, nil
}

// PullRequestFiles implements ci.Adapter.
func (a *Adapter) PullRequestFiles(ctx context.Context, number int) ([]string, error) {
	key := fmt.Sprintf("files/%s/%d", a.repo, number)
	var files []string
	if a.cache.Load(key, &files) {
		return files, nil
	}
	const maxFilePages = 30
	for page := 1; page <= maxFilePages; page++ {
		var d []struct {
			Filename string `json:"filename"`
		}
		if err := a.api.Get(ctx, fmt.Sprintf("repos/%s/pulls/%d/files?per_page=%d&page=%d", a.repo, number, perPage, page), &d); err != nil {
			return nil, err
		}
		for _, f := range d {
			files = append(files, f.Filename)
		}
		if len(d) < perPage {
			break
		}
	}
	a.cache.Save(key, files)
	return files, nil
}

const maxPRPages = 50

type prEntry struct {
	number    int
	base      string
	created   time.Time
	closed    time.Time // zero while open
	mergedAt  *time.Time
	updatedAt time.Time
}

// attributePRs fills Run.PRs for runs whose payload has no pull_requests, which
// GitHub leaves empty for fork PRs and many others. It lists PRs once and
// matches by head repository and branch within the PR's lifetime.
func (a *Adapter) attributePRs(ctx context.Context, out []ci.Run, raw []apiRun, q ci.Query) error {
	need := false
	for _, r := range out {
		if len(r.PRs) == 0 {
			need = true
			break
		}
	}
	if !need {
		return nil
	}
	idx := map[string][]prEntry{}
	for page := 1; page <= maxPRPages; page++ {
		var d []struct {
			Number    int        `json:"number"`
			State     string     `json:"state"`
			CreatedAt time.Time  `json:"created_at"`
			UpdatedAt time.Time  `json:"updated_at"`
			ClosedAt  *time.Time `json:"closed_at"`
			MergedAt  *time.Time `json:"merged_at"`
			Base      struct {
				Ref string `json:"ref"`
			} `json:"base"`
			Head struct {
				Ref  string `json:"ref"`
				Repo *struct {
					FullName string `json:"full_name"`
				} `json:"repo"`
			} `json:"head"`
		}
		path := fmt.Sprintf("repos/%s/pulls?state=all&sort=updated&direction=desc&per_page=%d&page=%d", a.repo, perPage, page)
		if err := a.api.Get(ctx, path, &d); err != nil {
			return err
		}
		stop := false
		for _, p := range d {
			if !q.Since.IsZero() && p.UpdatedAt.Before(q.Since) {
				stop = true
				continue
			}
			if p.State == "closed" {
				a.cache.Save(fmt.Sprintf("pr/%s/%d", a.repo, p.Number), ci.PullRequest{Number: p.Number, Merged: p.MergedAt != nil})
			}
			if p.Head.Repo == nil {
				continue
			}
			e := prEntry{number: p.Number, base: p.Base.Ref, created: p.CreatedAt, mergedAt: p.MergedAt, updatedAt: p.UpdatedAt}
			if p.ClosedAt != nil {
				e.closed = *p.ClosedAt
			}
			key := p.Head.Repo.FullName + ":" + p.Head.Ref
			idx[key] = append(idx[key], e)
		}
		if stop || len(d) < perPage {
			break
		}
	}
	for i := range out {
		if len(out[i].PRs) > 0 {
			continue
		}
		for _, e := range idx[raw[i].HeadRepo.FullName+":"+raw[i].HeadBranch] {
			if out[i].CreatedAt.Before(e.created) || (!e.closed.IsZero() && out[i].CreatedAt.After(e.closed)) {
				continue
			}
			out[i].PRs = append(out[i].PRs, ci.PRRef{Number: e.number, BaseRef: e.base})
		}
	}
	return nil
}

// MergedPRCount implements ci.MergeCounter.
func (a *Adapter) MergedPRCount(ctx context.Context, q ci.Query) (int, error) {
	prs, err := a.MergedPRs(ctx, q)
	return len(prs), err
}

// MergedPRs implements ci.MergeLister by listing recently updated closed PRs
// and keeping those merged in the window. The listing is sorted by update
// time, which is never earlier than merge time, so it stops at the first PR
// last updated before the window; this avoids the 1000 result cap of search.
func (a *Adapter) MergedPRs(ctx context.Context, q ci.Query) ([]ci.MergedPR, error) {
	var out []ci.MergedPR
	for page := 1; page <= maxPRPages; page++ {
		var d []struct {
			Number    int        `json:"number"`
			CreatedAt time.Time  `json:"created_at"`
			UpdatedAt time.Time  `json:"updated_at"`
			MergedAt  *time.Time `json:"merged_at"`
			Base      struct {
				Ref string `json:"ref"`
			} `json:"base"`
		}
		path := fmt.Sprintf("repos/%s/pulls?state=closed&sort=updated&direction=desc&per_page=%d&page=%d", a.repo, perPage, page)
		if err := a.api.Get(ctx, path, &d); err != nil {
			return nil, err
		}
		stop := false
		for _, p := range d {
			if !q.Since.IsZero() && p.UpdatedAt.Before(q.Since) {
				stop = true
				continue
			}
			if p.MergedAt == nil || (q.Branch != "" && p.Base.Ref != q.Branch) {
				continue
			}
			if p.MergedAt.Before(q.Since) || (!q.Until.IsZero() && p.MergedAt.After(q.Until)) {
				continue
			}
			out = append(out, ci.MergedPR{Number: p.Number, CreatedAt: p.CreatedAt, MergedAt: *p.MergedAt})
		}
		if stop || len(d) < perPage {
			break
		}
	}
	return out, nil
}
