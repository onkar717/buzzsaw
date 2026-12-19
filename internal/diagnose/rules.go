package diagnose

import (
	"fmt"
	"sort"
	"strings"

	"github.com/hivecommons/buzzsaw/internal/ci"
	"github.com/hivecommons/buzzsaw/internal/recommend"
	"github.com/hivecommons/buzzsaw/internal/stats"
	"github.com/hivecommons/buzzsaw/internal/waste"
)

// docsOnlySkip finds jobs that only ever passed on docs-only PRs.
func (a *analysis) docsOnlySkip() []recommend.Recommendation {
	type acc struct {
		workflow, job string
		mins          float64
		passes        int
		prs           map[int]bool
		fails         []string
	}
	groups := map[string]*acc{}
	for _, r := range a.runs {
		pr, ok := a.docs.headPR[r.HeadSHA]
		if !ok || !a.docs.docPRs[pr] {
			continue
		}
		for _, j := range r.Jobs {
			if !j.Ran() {
				continue
			}
			key := r.Workflow + "\x00" + Normalize(j.Name)
			g := groups[key]
			if g == nil {
				g = &acc{workflow: r.Workflow, job: Normalize(j.Name), prs: map[int]bool{}}
				groups[key] = g
			}
			switch j.Conclusion {
			case ci.ConclusionSuccess:
				g.passes++
				g.mins += j.Minutes()
				g.prs[pr] = true
			case ci.ConclusionFailure:
				g.fails = append(g.fails, fmt.Sprintf("PR #%d failed %q on a docs-only diff", pr, j.Name))
			}
		}
	}
	var out []recommend.Recommendation
	for _, g := range groups {
		perHead := g.mins / a.heads()
		if g.passes < a.opts.MinSamples || len(g.fails) > 0 || perHead < minSavingPerHead {
			continue
		}
		t := recommend.Target{Workflow: g.workflow, Job: g.job}
		r := a.base(recommend.RuleDocsOnlySkip, fmt.Sprintf("Skip %q (%s) on docs-only changes", g.job, g.workflow), t)
		r.Evidence = recommend.Evidence{
			Summary: fmt.Sprintf("Across the last %d merged PRs, %q passed on %d heads of PRs whose final diff touched only documentation and never failed there. Heads are attributed using each PR's final diff, so early heads of a PR that later became docs-only can be overcounted.", a.docs.prsChecked, g.job, g.passes),
			Metrics: []recommend.Metric{metric("passes on docs-only heads", float64(g.passes), "jobs"), metric("docs-only PRs", float64(len(g.prs)), "PRs"), metric("minutes spent on docs-only heads", g.mins, "min"), metric("heads in window", a.heads(), "heads")},
		}
		r.ProposedChange.Kind = "path_filter"
		r.ProposedChange.Description = fmt.Sprintf("Add a paths-ignore (or a changes-detection gate) so job %q in workflow %q does not run when every changed file is documentation (docs/, *.md, *.rst, *.txt, LICENSE).", g.job, g.workflow)
		r.Outcome = fmt.Sprintf("Docs-only PRs stop consuming about %s runner minutes per head on average across all heads.", fmtF(perHead))
		r.AcceptanceCriteria = []string{
			fmt.Sprintf("Job %q does not run on a PR that only changes documentation.", g.job),
			fmt.Sprintf("Job %q still runs on any PR that changes a non-documentation file.", g.job),
			"If the job is a required check, a skipped result is accepted by branch protection or the merge queue.",
		}
		r.EstMinutesSaved = recommend.Saving{Value: round(perHead), Label: recommend.LabelMeasured, Basis: "Observed runner minutes of this job on docs-only heads divided by all heads in the window; no assumed factor."}
		r.SafetyCheck.Description = "Replay the proposed docs-only filter over the last merged PRs: the job must never have failed on a docs-only diff, so skipping it could not have hidden a failure."
		r.SafetyCheck.Replay = recommend.Replay{Status: recommend.ReplayPass, PRsChecked: a.docs.prsChecked, PRsAffected: len(g.prs), Violations: []string{}, Detail: fmt.Sprintf("%d docs-only PRs would skip the job; 0 failures would have been masked.", len(g.prs))}
		if a.docs.prsChecked < a.opts.MinSamples {
			r.SafetyCheck.Replay.Status = recommend.ReplayInsufficient
		}
		r.Rollback = "Revert the paths-ignore or gate change; the job runs on every PR again."
		r.Size = recommend.SizeS
		out = append(out, r)
	}
	return out
}

type laneAcc struct {
	mins  map[string]float64 // workflow -> minutes on co-occurring heads
	heads map[string]bool
}

// duplicateLanes finds the same job name running under two workflows on one head.
func (a *analysis) duplicateLanes() []recommend.Recommendation {
	// head -> normalized name -> workflow -> minutes
	byHead := map[string]map[string]map[string]float64{}
	for _, r := range a.runs {
		for _, j := range r.Jobs {
			if !j.Ran() {
				continue
			}
			n := strings.ToLower(Normalize(j.Name))
			if byHead[r.HeadSHA] == nil {
				byHead[r.HeadSHA] = map[string]map[string]float64{}
			}
			if byHead[r.HeadSHA][n] == nil {
				byHead[r.HeadSHA][n] = map[string]float64{}
			}
			byHead[r.HeadSHA][n][r.Workflow] += j.Minutes()
		}
	}
	lanes := map[string]*laneAcc{}
	for sha, names := range byHead {
		for n, wfs := range names {
			if len(wfs) < 2 {
				continue
			}
			l := lanes[n]
			if l == nil {
				l = &laneAcc{mins: map[string]float64{}, heads: map[string]bool{}}
				lanes[n] = l
			}
			l.heads[sha] = true
			for wf, m := range wfs {
				l.mins[wf] += m
			}
		}
	}
	var out []recommend.Recommendation
	for n, l := range lanes {
		if len(l.heads) < a.opts.MinSamples {
			continue
		}
		wfs := make([]string, 0, len(l.mins))
		for wf := range l.mins {
			wfs = append(wfs, wf)
		}
		sort.Strings(wfs)
		cheapest := -1.0
		for _, wf := range wfs {
			if cheapest < 0 || l.mins[wf] < cheapest {
				cheapest = l.mins[wf]
			}
		}
		perHead := cheapest / a.heads()
		if perHead < minSavingPerHead {
			continue
		}
		t := recommend.Target{Workflow: strings.Join(wfs, ", "), Job: n}
		r := a.base(recommend.RuleDuplicateLanes, fmt.Sprintf("Remove duplicated lane %q (runs in %s)", n, strings.Join(wfs, " and ")), t)
		r.Evidence = recommend.Evidence{
			Summary: fmt.Sprintf("A job named %q ran under %d workflows on the same head for %d heads. If they check the same thing, one is redundant.", n, len(wfs), len(l.heads)),
			Metrics: []recommend.Metric{metric("heads with the duplicate", float64(len(l.heads)), "heads"), metric("minutes in the cheaper copy", cheapest, "min")},
		}
		r.ProposedChange.Kind = "dedupe_job"
		r.ProposedChange.Description = fmt.Sprintf("Confirm the copies of %q in %s are equivalent, then keep one and delete or gate the others.", n, strings.Join(wfs, ", "))
		r.Outcome = fmt.Sprintf("One copy of %q stops running, saving about %s runner minutes per head.", n, fmtF(perHead))
		r.AcceptanceCriteria = []string{fmt.Sprintf("Exactly one workflow runs %q on a PR head.", n), "Required-check names in branch protection or the merge queue still resolve."}
		r.EstMinutesSaved = recommend.Saving{Value: round(perHead), Label: recommend.LabelEstimate, Basis: "Minutes of the cheaper copy on heads where both ran, over all heads. Estimate because Buzzsaw cannot prove the copies are equivalent."}
		r.SafetyCheck.Description = "Equivalence of the duplicates must be confirmed by a human or the reviewing PR; history alone cannot prove two jobs check the same thing."
		r.SafetyCheck.Replay = notApplicable("Structural change; no history replay applies. Verified after merge by re-measuring.")
		r.Rollback = "Restore the removed job definition."
		r.Size = recommend.SizeS
		out = append(out, r)
	}
	return out
}

// shardImbalance flags matrix shards whose durations are very uneven.
func (a *analysis) shardImbalance() []recommend.Recommendation {
	type key struct{ wf, name string }
	type obs struct {
		ratios, gaps, cvs []float64
	}
	groups := map[key]*obs{}
	for _, r := range a.runs {
		byName := map[string][]float64{}
		for _, j := range r.Jobs {
			if j.Ran() && j.Conclusion == ci.ConclusionSuccess {
				n := Normalize(j.Name)
				byName[n] = append(byName[n], j.Minutes())
			}
		}
		for n, durs := range byName {
			if len(durs) < minShards {
				continue
			}
			mean := stats.Mean(durs)
			if mean <= 0 {
				continue
			}
			k := key{r.Workflow, n}
			o := groups[k]
			if o == nil {
				o = &obs{}
				groups[k] = o
			}
			o.ratios = append(o.ratios, stats.Max(durs)/mean)
			o.gaps = append(o.gaps, stats.Max(durs)-mean)
			o.cvs = append(o.cvs, stats.StdDev(durs)/mean)
		}
	}
	var out []recommend.Recommendation
	for k, o := range groups {
		ratio := stats.Median(o.ratios)
		if len(o.ratios) < a.opts.MinSamples || ratio < imbalanceRatio {
			continue
		}
		wallPerHead := stats.Sum(o.gaps) / a.heads()
		if wallPerHead < minSavingPerHead {
			continue
		}
		t := recommend.Target{Workflow: k.wf, Job: k.name}
		r := a.base(recommend.RuleShardImbalance, fmt.Sprintf("Rebalance shards of %q (%s)", k.name, k.wf), t)
		r.Evidence = recommend.Evidence{
			Summary: fmt.Sprintf("In %d runs the slowest shard of %q took a median of %.1fx the mean shard duration, so the run waits on one straggler while other runners idle or finish early.", len(o.ratios), k.name, ratio),
			Metrics: []recommend.Metric{metric("median slowest/mean shard ratio", ratio, "x"), metric("median duration spread (stddev/mean)", stats.Median(o.cvs), "ratio"), metric("runs analysed", float64(len(o.ratios)), "runs"), metric("straggler minutes over mean", stats.Sum(o.gaps), "min")},
		}
		r.ProposedChange.Kind = "rebalance_shards"
		r.ProposedChange.Description = fmt.Sprintf("Assign tests to shards by recorded duration (time-balanced slicing) instead of by count or name for %q.", k.name)
		r.Outcome = fmt.Sprintf("Slowest shard approaches the mean, cutting wall time by about %s minutes per head with unchanged total runner minutes.", fmtF(wallPerHead))
		r.AcceptanceCriteria = []string{fmt.Sprintf("Median slowest/mean shard ratio for %q is below %.1f.", k.name, imbalanceRatio), "Total runner minutes per head do not increase."}
		r.EstMinutesSaved = recommend.Saving{Value: 0, Label: recommend.LabelEstimate, Basis: "Rebalancing moves work between shards; total runner minutes stay about the same."}
		w := recommend.Saving{Value: round(wallPerHead), Label: recommend.LabelEstimate, Basis: "Sum over runs of (slowest shard minus mean shard) divided by all heads, assuming perfect balance."}
		r.EstWallSaved = &w
		r.SafetyCheck.Description = "Shard assignment changes which runner runs a test, not which tests run; verify the union of shards equals the full test set."
		r.SafetyCheck.Replay = notApplicable("Structural change; no history replay applies. Verified after merge by re-measuring.")
		r.Rollback = "Restore the previous shard assignment."
		r.Size = recommend.SizeM
		out = append(out, r)
	}
	return out
}

// cancelledWaste flags workflows where a large share of minutes ends cancelled.
func (a *analysis) cancelledWaste() []recommend.Recommendation {
	var out []recommend.Recommendation
	for _, w := range a.rep.Workflows {
		if w.TotalMinutes <= 0 || w.CancelMinutes/w.TotalMinutes < cancelShareThresh {
			continue
		}
		perHead := w.CancelMinutes / a.heads()
		if perHead < minCancelPerHead {
			continue
		}
		t := recommend.Target{Workflow: w.Name}
		r := a.base(recommend.RuleCancelledWaste, fmt.Sprintf("Reduce cancelled work in %q", w.Name), t)
		r.Evidence = recommend.Evidence{
			Summary: fmt.Sprintf("%.0f%% of the runner minutes of %q ended cancelled, typically from superseded pushes. Cancelled minutes are paid for and produce no result.", w.CancelMinutes/w.TotalMinutes*100, w.Name),
			Metrics: []recommend.Metric{metric("cancelled minutes", w.CancelMinutes, "min"), metric("cancelled share of workflow minutes", w.CancelMinutes/w.TotalMinutes*100, "%"), metric("cancelled minutes per head", perHead, "min")},
		}
		saved := perHead * cancelRecoverable
		r.ProposedChange.Kind = "gate_expensive_jobs"
		r.ProposedChange.Description = fmt.Sprintf("In %q, make expensive jobs depend on a fast preflight job (needs:) so a superseded push cancels cheap work first, and keep concurrency cancel-in-progress for PR heads.", w.Name)
		r.Outcome = fmt.Sprintf("Fewer expensive minutes are cancelled midway, saving about %s runner minutes per head.", fmtF(saved))
		r.AcceptanceCriteria = []string{fmt.Sprintf("Cancelled share of minutes for %q falls below %.0f%% over 20 or more heads.", w.Name, cancelShareThresh*100), "No required check is skipped on a valid head."}
		r.EstMinutesSaved = recommend.Saving{Value: round(saved), Label: recommend.LabelEstimate, Basis: fmt.Sprintf("Cancelled minutes per head times an assumed recoverable fraction of %.0f%%.", cancelRecoverable*100)}
		r.SafetyCheck.Description = "Gating changes job ordering, not which checks run; confirm all required jobs still run on a final head."
		r.SafetyCheck.Replay = notApplicable("Ordering change; no history replay applies. Verified after merge by re-measuring.")
		r.Rollback = "Remove the needs: dependency."
		r.Size = recommend.SizeM
		out = append(out, r)
	}
	return out
}

// highRerunRate flags workflows with many reruns (run attempt above one).
func (a *analysis) highRerunRate() []recommend.Recommendation {
	type acc struct {
		runs, reruns int
		rerunMins    float64
	}
	g := map[string]*acc{}
	for _, r := range a.runs {
		x := g[r.Workflow]
		if x == nil {
			x = &acc{}
			g[r.Workflow] = x
		}
		x.runs++
		if r.Attempt > 1 {
			x.reruns++
			for _, j := range r.Jobs {
				x.rerunMins += j.Minutes()
			}
		}
	}
	var out []recommend.Recommendation
	for wf, x := range g {
		share := float64(x.reruns) / float64(x.runs)
		perHead := x.rerunMins / a.heads()
		if x.reruns < a.opts.MinSamples || share < rerunShareThresh || perHead < minSavingPerHead {
			continue
		}
		t := recommend.Target{Workflow: wf}
		r := a.base(recommend.RuleHighRerunRate, fmt.Sprintf("Cut reruns of %q", wf), t)
		r.Evidence = recommend.Evidence{
			Summary: fmt.Sprintf("%.0f%% of %d runs of %q are reruns (attempt 2 or later), a sign of flaky tests or infrastructure failures. Only the final attempt is visible through the API, so earlier attempts add to the cost shown here.", share*100, x.runs, wf),
			Metrics: []recommend.Metric{metric("reruns", float64(x.reruns), "runs"), metric("rerun share", share*100, "%"), metric("minutes in final rerun attempts", x.rerunMins, "min")},
		}
		r.ProposedChange.Kind = "fix_flakes"
		r.ProposedChange.Description = fmt.Sprintf("Identify the jobs in %q that fail then pass on the same SHA, quarantine or fix those tests, and add infrastructure retry only for runner-loss failures.", wf)
		r.Outcome = fmt.Sprintf("Reruns of %q fall below %.0f%% of runs, saving up to %s runner minutes per head.", wf, rerunShareThresh*100, fmtF(perHead))
		r.AcceptanceCriteria = []string{fmt.Sprintf("Rerun share of %q is below %.0f%% over 20 or more heads.", wf, rerunShareThresh*100)}
		r.EstMinutesSaved = recommend.Saving{Value: round(perHead), Label: recommend.LabelEstimate, Basis: "Minutes of rerun attempts per head, an upper bound that assumes every rerun is avoidable."}
		r.SafetyCheck.Description = "Quarantining a test hides its failures; require an owner and expiry for every quarantined test."
		r.SafetyCheck.Replay = notApplicable("Flake fixes cannot be replayed from history. Verified after merge by re-measuring.")
		r.Rollback = "Remove the quarantine or retry setting."
		r.Size = recommend.SizeL
		out = append(out, r)
	}
	return out
}

// retryInflated flags a high number of heads per merged PR.
func (a *analysis) retryInflated() []recommend.Recommendation {
	m := a.rep.Merged
	if m.Count < a.opts.MinSamples || m.HeadsPerPRMean < retryHeadsPerPR {
		return nil
	}
	savedPerPR := a.rep.MinutesPerHead * (m.HeadsPerPRMean - targetHeadsPerPR)
	perHead := savedPerPR / m.HeadsPerPRMean
	if perHead < minSavingPerHead {
		return nil
	}
	t := recommend.Target{}
	r := a.base(recommend.RuleRetryInflatedHds, "Reduce heads per merged PR (stale-base reruns)", t)
	r.Evidence = recommend.Evidence{
		Summary: fmt.Sprintf("Merged PRs needed %.2f heads on average, so each merged PR costs %.0f runner minutes instead of about %.0f for a single head. Pushes and rebases against a moving base multiply cost.", m.HeadsPerPRMean, m.MinutesPerPR, a.rep.MinutesPerHead),
		Metrics: []recommend.Metric{metric("heads per merged PR", m.HeadsPerPRMean, "heads"), metric("minutes per merged PR", m.MinutesPerPR, "min"), metric("minutes per head", a.rep.MinutesPerHead, "min"), metric("merged PRs", float64(m.Count), "PRs")},
	}
	r.ProposedChange.Kind = "merge_queue"
	r.ProposedChange.Description = "Run authoritative checks once per batch in a merge queue (or Tide batching) and run only fast checks per PR push, so a moving base no longer forces full-suite reruns."
	r.Outcome = fmt.Sprintf("Heads per merged PR approach %.2f, saving about %s runner minutes per head.", targetHeadsPerPR, fmtF(perHead))
	r.AcceptanceCriteria = []string{fmt.Sprintf("Heads per merged PR is at most %.2f over 20 or more merged PRs.", targetHeadsPerPR), "Minutes per merged PR falls, measured by buzzsaw measure."}
	r.EstMinutesSaved = recommend.Saving{Value: round(perHead), Label: recommend.LabelEstimate, Basis: fmt.Sprintf("Minutes per head times (heads per PR minus an assumed target of %.2f) divided by heads per PR.", targetHeadsPerPR)}
	r.SafetyCheck.Description = "A queue changes when the full suite runs, not whether it runs; confirm the queue's merge method and required checks match current branch rules."
	r.SafetyCheck.Replay = notApplicable("Process change; no history replay applies. Verified after merge by re-measuring.")
	r.Rollback = "Disable the merge queue and return to direct merges."
	r.Size = recommend.SizeL
	return []recommend.Recommendation{r}
}

func fmtF(v float64) string { return fmt.Sprintf("%.1f", v) }

// wasteRules maps the waste classes that get their own recommendation to a
// rule id and change kind. Cancelled waste keeps its per-workflow rule above.
var wasteRules = map[string]struct{ rule, kind, rollback string }{
	waste.ClassUnchangedSchedule: {recommend.RuleUnchangedSched, "skip_unchanged_schedule", "Remove the SHA comparison step; the schedule runs on every tick again."},
	waste.ClassDuplicateEvent:    {recommend.RuleDuplicateEvent, "dedupe_triggers", "Remove the event guard or concurrency group; every trigger runs again."},
	waste.ClassRedRerun:          {recommend.RuleRedRerun, "classify_before_rerun", "Allow unconditional reruns again."},
	waste.ClassTimedOut:          {recommend.RuleTimedOut, "set_timeout", "Remove or raise timeout-minutes."},
	waste.ClassWaitPolling:       {recommend.RuleWaitPolling, "split_wait_job", "Merge the split jobs back into one."},
}

// wasteClasses turns each waste class with a material share of a workflow's
// minutes into a recommendation that cites the class evidence.
func (a *analysis) wasteClasses() []recommend.Recommendation {
	wfMinutes := map[string]float64{}
	for _, w := range a.rep.Workflows {
		wfMinutes[w.Name] = w.TotalMinutes
	}
	var out []recommend.Recommendation
	for _, class := range waste.Order {
		spec, ok := wasteRules[class]
		if !ok {
			continue
		}
		c := a.waste.Class(class)
		for _, wf := range c.Workflows {
			total := wfMinutes[wf.Workflow]
			perHead := wf.Minutes / a.heads()
			if total <= 0 || wf.Minutes/total < wasteShareThresh || perHead < minSavingPerHead || wf.Jobs < a.opts.MinSamples {
				continue
			}
			t := recommend.Target{Workflow: wf.Workflow}
			r := a.base(spec.rule, fmt.Sprintf("Cut %s waste in %q", class, wf.Workflow), t)
			r.Evidence = recommend.Evidence{
				Summary: fmt.Sprintf("%.0f%% of the runner minutes of %q (%s min over %d jobs) fall in the %s waste class, measured with each job counted in one class only. Example runs: %s.", wf.Minutes/total*100, wf.Workflow, fmtF(wf.Minutes), wf.Jobs, class, exampleList(c.Examples, wf.Workflow)),
				Metrics: []recommend.Metric{metric(class+" minutes", wf.Minutes, "min"), metric(class+" share of workflow minutes", wf.Minutes/total*100, "%"), metric(class+" minutes per head", perHead, "min"), metric(class+" jobs", float64(wf.Jobs), "jobs")},
			}
			r.ProposedChange.Kind = spec.kind
			r.ProposedChange.Description = fmt.Sprintf("In %q: %s", wf.Workflow, c.Hint)
			r.Outcome = fmt.Sprintf("The %s class of %q approaches zero, saving up to %s runner minutes per head.", class, wf.Workflow, fmtF(perHead))
			r.AcceptanceCriteria = []string{fmt.Sprintf("%s share of minutes for %q falls below %.0f%% over 20 or more heads.", class, wf.Workflow, wasteShareThresh*100), "No required check is skipped on a valid head."}
			r.EstMinutesSaved = recommend.Saving{Value: round(perHead), Label: recommend.LabelEstimate, Basis: fmt.Sprintf("Measured %s minutes in this workflow divided by all heads in the window; an estimate because it assumes the class is removed entirely.", class)}
			r.SafetyCheck.Description = "The change removes or reorders runs that produced no result; confirm every required check still runs once on a final head."
			r.SafetyCheck.Replay = notApplicable("Trigger or timeout change; no history replay applies. Verified after merge by re-measuring the waste table.")
			r.Rollback = spec.rollback
			r.Size = recommend.SizeS
			out = append(out, r)
		}
	}
	return out
}

// exampleList renders the example runs of one workflow as links or ids.
func exampleList(ex []waste.Example, workflow string) string {
	var parts []string
	for _, e := range ex {
		if e.Workflow != workflow {
			continue
		}
		if e.URL != "" {
			parts = append(parts, e.URL)
		} else {
			parts = append(parts, fmt.Sprintf("run %d", e.RunID))
		}
	}
	if len(parts) == 0 {
		return "none recorded"
	}
	return strings.Join(parts, ", ")
}
