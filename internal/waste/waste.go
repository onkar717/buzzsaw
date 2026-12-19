// Package waste classifies runner minutes that produced no useful result into
// named classes. Every ran job is assigned to at most one class, so the class
// minutes never double count and their sum never exceeds the total minutes.
// Everything here is measured from history; no factor is assumed.
package waste

import (
	"cmp"
	"fmt"
	"io"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/hivecommons/buzzsaw/internal/ci"
	"github.com/hivecommons/buzzsaw/internal/recommend"
	"github.com/hivecommons/buzzsaw/internal/stats"
)

// Classes, in the order minutes are claimed. Run-level classes come first so
// a cancelled job inside a duplicate run counts once, as duplicate.
const (
	ClassUnchangedSchedule = "unchanged-schedule"
	ClassDuplicateEvent    = "duplicate-event"
	ClassRedRerun          = "red-rerun"
	ClassTimedOut          = "timed-out"
	ClassCancelled         = "cancelled"
	ClassWaitPolling       = "wait-polling"
)

// Order is the fixed class order used for classification and output.
var Order = []string{ClassUnchangedSchedule, ClassDuplicateEvent, ClassRedRerun, ClassTimedOut, ClassCancelled, ClassWaitPolling}

const (
	maxExamples    = 3
	shareDecimals  = 4
	minuteDecimals = 2
	githubBackend  = "github-actions"
)

// Fix hints per class. They name the mechanism, not a generic cleanup.
var hints = map[string]string{
	ClassUnchangedSchedule: "Skip the scheduled run when the head SHA has not changed since the last scheduled run (compare against the previous run's SHA in a first step, or gate on a push since the last cron).",
	ClassDuplicateEvent:    "Guard the second trigger on the same SHA: filter label, comment and workflow_run events with an if: on the event payload, or use a concurrency group keyed on the SHA so one run per head survives.",
	ClassRedRerun:          "Do not rerun a red head without a change; classify the failure first and rerun once only for infrastructure loss.",
	ClassTimedOut:          "Set timeout-minutes to about 1.5x the job's p95 duration so a hung job releases its slot instead of running to the default cap.",
	ClassCancelled:         "Make expensive jobs depend on a fast preflight (needs:) so a superseded push cancels cheap work first; keep concurrency cancel-in-progress on PR heads.",
	ClassWaitPolling:       "Split the work before and after the wait into separate jobs joined with needs:, so no runner idles while polling another job's result.",
}

// waitPattern matches job names whose purpose is to wait for something else.
var waitPattern = regexp.MustCompile(`(?i)(^|[^a-z])(wait|await|poll|polling)([^a-z]|$)`)

// Example links one run that exhibits a class.
type Example struct {
	RunID    int64  `json:"run_id"`
	Workflow string `json:"workflow"`
	Job      string `json:"job,omitempty"`
	URL      string `json:"url,omitempty"`
}

// WorkflowMinutes is a class's minutes inside one workflow.
type WorkflowMinutes struct {
	Workflow string  `json:"workflow"`
	Minutes  float64 `json:"minutes"`
	Jobs     int     `json:"jobs"`
}

// Class is one row of the waste table.
type Class struct {
	Name      string            `json:"name"`
	Minutes   float64           `json:"minutes"`
	Share     float64           `json:"share_of_total"`
	Jobs      int               `json:"jobs"`
	Workflows []WorkflowMinutes `json:"workflows"`
	Examples  []Example         `json:"examples"`
	Hint      string            `json:"fix_hint"`
}

// Table is the waste taxonomy for one window. Classes is in Order and
// includes zero rows so consumers see every class that was checked.
type Table struct {
	Label        string  `json:"label"` // always measured
	TotalMinutes float64 `json:"total_minutes"`
	WasteMinutes float64 `json:"waste_minutes"`
	WasteShare   float64 `json:"waste_share_of_total"`
	Classes      []Class `json:"classes"`
}

// Class returns the row for name, or a zero row when it is unknown.
func (t Table) Class(name string) Class {
	for _, c := range t.Classes {
		if c.Name == name {
			return c
		}
	}
	return Class{Name: name}
}

type classAcc struct {
	minutes  float64
	jobs     int
	byWF     map[string]*WorkflowMinutes
	examples map[int64]Example
}

// Classify builds the waste table over runs. repo and backend build example
// links; only the GitHub Actions backend has a known run URL shape.
func Classify(repo, backend string, runs []ci.Run) Table {
	ordered := make([]ci.Run, len(runs))
	copy(ordered, runs)
	sort.SliceStable(ordered, func(i, j int) bool {
		if !ordered[i].CreatedAt.Equal(ordered[j].CreatedAt) {
			return ordered[i].CreatedAt.Before(ordered[j].CreatedAt)
		}
		return ordered[i].ID < ordered[j].ID
	})
	acc := map[string]*classAcc{}
	for _, name := range Order {
		acc[name] = &classAcc{byWF: map[string]*WorkflowMinutes{}, examples: map[int64]Example{}}
	}
	claim := func(class string, r ci.Run, j ci.Job) {
		a := acc[class]
		m := j.Minutes()
		a.minutes += m
		a.jobs++
		wf := a.byWF[r.Workflow]
		if wf == nil {
			wf = &WorkflowMinutes{Workflow: r.Workflow}
			a.byWF[r.Workflow] = wf
		}
		wf.Minutes += m
		wf.Jobs++
		if _, seen := a.examples[r.ID]; !seen {
			a.examples[r.ID] = Example{RunID: r.ID, Workflow: r.Workflow, Job: j.Name, URL: runURL(repo, backend, r.ID)}
		}
	}

	var total float64
	lastScheduleSHA := map[string]string{} // workflow -> head SHA of the previous scheduled run
	firstRun := map[string]bool{}          // workflow + head SHA already ran once
	for _, r := range ordered {
		runClass := runLevelClass(r, lastScheduleSHA, firstRun)
		for _, j := range r.Jobs {
			if !j.Ran() {
				continue
			}
			total += j.Minutes()
			if runClass != "" {
				claim(runClass, r, j)
				continue
			}
			if c := jobLevelClass(j); c != "" {
				claim(c, r, j)
			}
		}
	}

	t := Table{Label: recommend.LabelMeasured, TotalMinutes: stats.Round(total, minuteDecimals)}
	var waste float64
	for _, name := range Order {
		a := acc[name]
		waste += a.minutes
		t.Classes = append(t.Classes, buildClass(name, a, total))
	}
	t.WasteMinutes = stats.Round(waste, minuteDecimals)
	if total > 0 {
		t.WasteShare = stats.Round(waste/total, shareDecimals)
	}
	return t
}

// runLevelClass decides whether the whole run is waste and records the run in
// the trackers either way. Runs are visited in creation order.
func runLevelClass(r ci.Run, lastScheduleSHA map[string]string, firstRun map[string]bool) string {
	if r.Event == ci.EventSchedule {
		prev, ok := lastScheduleSHA[r.Workflow]
		lastScheduleSHA[r.Workflow] = r.HeadSHA
		if ok && prev == r.HeadSHA {
			return ClassUnchangedSchedule
		}
		return ""
	}
	if r.Attempt > 1 {
		if r.Conclusion == ci.ConclusionFailure || r.Conclusion == ci.ConclusionTimedOut {
			return ClassRedRerun
		}
		return ""
	}
	key := r.Workflow + "\x00" + r.HeadSHA
	if firstRun[key] {
		return ClassDuplicateEvent
	}
	firstRun[key] = true
	return ""
}

func jobLevelClass(j ci.Job) string {
	switch j.Conclusion {
	case ci.ConclusionTimedOut:
		return ClassTimedOut
	case ci.ConclusionCancelled:
		return ClassCancelled
	}
	if waitPattern.MatchString(j.Name) {
		return ClassWaitPolling
	}
	return ""
}

func buildClass(name string, a *classAcc, total float64) Class {
	c := Class{Name: name, Minutes: stats.Round(a.minutes, minuteDecimals), Jobs: a.jobs, Hint: hints[name], Workflows: []WorkflowMinutes{}, Examples: []Example{}}
	if total > 0 {
		c.Share = stats.Round(a.minutes/total, shareDecimals)
	}
	for _, wf := range a.byWF {
		wf.Minutes = stats.Round(wf.Minutes, minuteDecimals)
		c.Workflows = append(c.Workflows, *wf)
	}
	sort.Slice(c.Workflows, func(i, j int) bool {
		if c.Workflows[i].Minutes != c.Workflows[j].Minutes {
			return c.Workflows[i].Minutes > c.Workflows[j].Minutes
		}
		return c.Workflows[i].Workflow < c.Workflows[j].Workflow
	})
	for _, e := range a.examples {
		c.Examples = append(c.Examples, e)
	}
	slices.SortFunc(c.Examples, func(x, y Example) int { return cmp.Compare(x.RunID, y.RunID) })
	if len(c.Examples) > maxExamples {
		c.Examples = c.Examples[:maxExamples]
	}
	return c
}

func runURL(repo, backend string, id int64) string {
	if backend != githubBackend || repo == "" {
		return ""
	}
	return fmt.Sprintf("https://github.com/%s/actions/runs/%d", repo, id)
}

// WriteTable renders the taxonomy as a text table with one row per class.
func (t Table) WriteTable(w io.Writer) {
	fmt.Fprintf(w, "\nWaste by class (%s), %.1f of %.1f runner min (%.1f%%); each job counted in one class only:\n", t.Label, t.WasteMinutes, t.TotalMinutes, t.WasteShare*100)
	for _, c := range t.Classes {
		fmt.Fprintf(w, "  %8.1f min  %5.1f%%  %s", c.Minutes, c.Share*100, c.Name)
		if c.Minutes > 0 {
			var ex []string
			for _, e := range c.Examples {
				if e.URL != "" {
					ex = append(ex, e.URL)
				} else {
					ex = append(ex, fmt.Sprintf("run %d", e.RunID))
				}
			}
			fmt.Fprintf(w, "  e.g. %s\n      fix: %s", strings.Join(ex, ", "), c.Hint)
		}
		fmt.Fprintln(w)
	}
}
