package waste

import (
	"strconv"
	"testing"
	"time"

	"github.com/hivecommons/buzzsaw/internal/ci"
	"github.com/hivecommons/buzzsaw/internal/recommend"
	"github.com/hivecommons/buzzsaw/internal/testutil"
)

const (
	repo    = "acme/widgets"
	backend = "github-actions"
)

func at(min int) time.Time { return testutil.Epoch.Add(time.Duration(min) * time.Minute) }

// run builds a PR run; event is empty for PR triggers.
func run(id int64, wf, concl, sha string, attempt, createdMin int, event string, jobs ...ci.Job) ci.Run {
	r := ci.Run{ID: id, Workflow: wf, Conclusion: concl, HeadSHA: sha, Attempt: attempt, CreatedAt: at(createdMin), Event: event, Jobs: jobs}
	if event == "" {
		r.PRs = []ci.PRRef{{Number: 1, BaseRef: "main"}}
	}
	return r
}

// fixture builds one run per class plus clean runs, each class with distinct
// minutes so a wrong assignment shows up as a wrong total.
func fixture() []ci.Run {
	return []ci.Run{
		// Clean first run on head a: 10 min, no waste.
		run(1, "ci", "success", "a", 1, 0, "", testutil.Job("build", "success", 0, 10, 1)),
		// Same workflow and SHA again, attempt 1: a label or comment retrigger. 7 min, one job cancelled inside it still counts as duplicate.
		run(2, "ci", "cancelled", "a", 1, 1, "", testutil.Job("build", "success", 1, 4, 1), testutil.Job("test", "cancelled", 1, 3, 1)),
		// Rerun of a red head that stayed red: 5 min.
		run(3, "ci", "failure", "b", 2, 2, "", testutil.Job("build", "failure", 2, 5, 1)),
		// Rerun that went green is not waste here (the high-rerun-rate rule covers it): 6 min.
		run(4, "ci", "success", "c", 2, 3, "", testutil.Job("build", "success", 3, 6, 1)),
		// Job level classes on one clean head d: timed out 30, cancelled 2, wait polling 8, useful 9.
		run(5, "ci", "failure", "d", 1, 4, "", testutil.Job("e2e", ci.ConclusionTimedOut, 4, 30, 1), testutil.Job("lint", "cancelled", 4, 2, 1), testutil.Job("Wait for check", "success", 4, 8, 1), testutil.Job("unit", "success", 4, 9, 1)),
		// Scheduled runs: first on SHA e is useful (11 min), second on the same SHA is unchanged (12 min), third on SHA f is useful again (13 min).
		run(6, "nightly", "success", "e", 1, 5, ci.EventSchedule, testutil.Job("full", "success", 5, 11, 1)),
		run(7, "nightly", "success", "e", 1, 6, ci.EventSchedule, testutil.Job("full", "success", 6, 12, 1)),
		run(8, "nightly", "success", "f", 1, 7, ci.EventSchedule, testutil.Job("full", "success", 7, 13, 1)),
		// Skipped jobs never count.
		run(9, "ci", "success", "g", 1, 8, "", ci.Job{Name: "poll", Conclusion: ci.ConclusionSkipped}),
	}
}

func TestClassifyEachClassOnce(t *testing.T) {
	tbl := Classify(repo, backend, fixture())
	cases := []struct {
		class   string
		minutes float64
		jobs    int
		runID   int64
		job     string
	}{
		{ClassUnchangedSchedule, 12, 1, 7, "full"},
		{ClassDuplicateEvent, 7, 2, 2, "build"},
		{ClassRedRerun, 5, 1, 3, "build"},
		{ClassTimedOut, 30, 1, 5, "e2e"},
		{ClassCancelled, 2, 1, 5, "lint"},
		{ClassWaitPolling, 8, 1, 5, "Wait for check"},
	}
	for _, c := range cases {
		t.Run(c.class, func(t *testing.T) {
			got := tbl.Class(c.class)
			if got.Minutes != c.minutes || got.Jobs != c.jobs {
				t.Fatalf("%s = %.2f min over %d jobs, want %.2f over %d", c.class, got.Minutes, got.Jobs, c.minutes, c.jobs)
			}
			if len(got.Examples) != 1 || got.Examples[0].RunID != c.runID || got.Examples[0].Job != c.job {
				t.Fatalf("examples %+v, want run %d job %q", got.Examples, c.runID, c.job)
			}
			if want := "https://github.com/acme/widgets/actions/runs/" + strconv.FormatInt(c.runID, 10); got.Examples[0].URL != want {
				t.Fatalf("url %q want %q", got.Examples[0].URL, want)
			}
			if got.Hint == "" || len(got.Workflows) != 1 || got.Workflows[0].Minutes != c.minutes {
				t.Fatalf("hint or workflow breakdown missing: %+v", got)
			}
		})
	}
	if tbl.Label != recommend.LabelMeasured {
		t.Errorf("label %q", tbl.Label)
	}
	// 10+7+5+6+49+11+12+13 ran minutes; waste 12+7+5+30+2+8.
	if tbl.TotalMinutes != 113 || tbl.WasteMinutes != 64 {
		t.Errorf("total %.2f waste %.2f, want 113 and 64", tbl.TotalMinutes, tbl.WasteMinutes)
	}
	if tbl.WasteMinutes > tbl.TotalMinutes || tbl.WasteShare != 0.5664 {
		t.Errorf("waste share %.4f", tbl.WasteShare)
	}
	if len(tbl.Classes) != len(Order) {
		t.Errorf("classes %d want %d", len(tbl.Classes), len(Order))
	}
}

func TestClassifySumNeverExceedsTotal(t *testing.T) {
	// Shuffle the fixture order: classification must not depend on input order.
	runs := fixture()
	for i, j := 0, len(runs)-1; i < j; i, j = i+1, j-1 {
		runs[i], runs[j] = runs[j], runs[i]
	}
	tbl := Classify(repo, backend, runs)
	var sum float64
	for _, c := range tbl.Classes {
		sum += c.Minutes
	}
	if sum != tbl.WasteMinutes || sum > tbl.TotalMinutes {
		t.Fatalf("class sum %.2f, waste %.2f, total %.2f", sum, tbl.WasteMinutes, tbl.TotalMinutes)
	}
	if tbl.Class(ClassDuplicateEvent).Minutes != 7 {
		t.Fatalf("duplicate detection depends on input order: %+v", tbl.Class(ClassDuplicateEvent))
	}
}

func TestClassifyOtherBackendHasNoURL(t *testing.T) {
	tbl := Classify(repo, "fake", fixture())
	if ex := tbl.Class(ClassCancelled).Examples; len(ex) != 1 || ex[0].URL != "" {
		t.Fatalf("expected no url for fake backend: %+v", ex)
	}
	empty := Classify(repo, backend, nil)
	if empty.TotalMinutes != 0 || empty.WasteShare != 0 || len(empty.Classes) != len(Order) {
		t.Fatalf("empty table %+v", empty)
	}
}

func TestWaitPattern(t *testing.T) {
	cases := map[string]bool{
		"Wait for check":      true,
		"wait-artifacts":      true,
		"await deploy":        true,
		"poll status":         true,
		"Polling upstream":    true,
		"waiter-tests":        false,
		"pollen-allergy-test": false,
		"build":               false,
	}
	for name, want := range cases {
		if got := waitPattern.MatchString(name); got != want {
			t.Errorf("waitPattern(%q)=%v want %v", name, got, want)
		}
	}
}
