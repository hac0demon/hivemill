package hm

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// reviewFix is a gated run on a real clone, with real detached jobs. A review command of a test notes each start in
// dir/count and its environment in dir/env.
type reviewFix struct {
	r    *Runner
	s    *SQLite
	run  *Run
	wt   string
	dir  string
	git  func(...string) string
	head string
}

func newReviewFix(t *testing.T) *reviewFix {
	t.Helper()
	r, s := testRunner(t, "claude-task-t-0001")
	wt, git, _ := requiredRepo(t, r, nil)
	r.Tools.Detach = detach
	r.Env.Actor = "owner"
	run := requiredRun(wt)
	run.State, run.PRURL = Gated, "https://github.com/zz-test/www/pull/7"
	run.Head = git("rev-parse", "HEAD")
	if err := s.PutRun(run); err != nil {
		t.Fatal(err)
	}
	f := &reviewFix{r: r, s: s, run: run, wt: wt, dir: t.TempDir(), git: git, head: run.Head}
	t.Cleanup(func() {
		for _, j := range f.r.ciJobs() {
			f.r.dropCIJob(j)
		}
	})
	return f
}

func (f *reviewFix) set(t *testing.T, body string) {
	t.Helper()
	cmd := fmt.Sprintf(`d=%s; echo run >> $d/count; echo "$HIVEMILL_PR $HIVEMILL_HEAD $HIVEMILL_BASE $HIVEMILL_TASK" > $d/env; `, f.dir) + body
	if err := f.r.SetProjectReview("www", cmd); err != nil {
		t.Fatal(err)
	}
}

func (f *reviewFix) runs() int {
	b, _ := os.ReadFile(filepath.Join(f.dir, "count"))
	return strings.Count(string(b), "run")
}

// settle makes passes until the review stage has an outcome: it lets the judge start (false), or the run leaves the
// gated state or the stage stops waiting.
func (f *reviewFix) settle(t *testing.T) bool {
	t.Helper()
	stop := false
	waitFor(t, "the review result", func() bool {
		stop = f.r.reviewStage(f.run)
		return !stop || f.run.State != Gated || (f.run.Review != nil && f.run.Review.State != reviewRunning)
	})
	return stop
}

func TestReviewStageAbsentByDefault(t *testing.T) {
	f := newReviewFix(t)
	if f.r.reviewStage(f.run) || f.run.Review != nil || f.run.Flow != nil || len(f.r.ciJobs()) != 0 {
		t.Fatalf("a project without a review command has no stage: %+v", f.run.Review)
	}
}

func TestReviewStartReturnsAtOnce(t *testing.T) {
	f := newReviewFix(t)
	f.set(t, "sleep 60")
	began := time.Now()
	if !f.r.reviewStage(f.run) || time.Since(began) > 10*time.Second {
		t.Fatalf("the starting pass waits for the command (%s)", time.Since(began))
	}
	if f.run.Review == nil || f.run.Review.State != reviewRunning || !strings.HasPrefix(f.run.MergeHold, "waiting on review since ") ||
		f.run.Flow == nil || f.run.Flow.State != FlowReview || f.run.State != Gated {
		t.Fatalf("state %s hold %q review %+v flow %+v", f.run.State, f.run.MergeHold, f.run.Review, f.run.Flow)
	}
	j := theJob(t, f.r, "T-0001")
	if !j.Review || j.Checkout == f.wt || j.Cmd == "" {
		t.Errorf("the job is a review job in its own checkout, not the worker's: %+v", j)
	}
	if gj := f.r.localJobOf("T-0001", f.head); gj != nil {
		t.Errorf("a review job is not the gate's job: %+v", gj)
	}
	tr := &ObsTask{Events: []Event{{TS: "2026-12-10T10:00:00Z", Event: "pr.flow", Data: map[string]any{"state": FlowReview}}}}
	if st, note := obsTaskState(tr, time.Now(), false); st != "review" || !strings.Contains(note, "2026-12-10T10:00:00Z") {
		t.Errorf("task list state %s %q", st, note)
	}
	tr.Events = append(tr.Events, Event{TS: "2026-12-10T10:30:00Z", Event: "pr.flow", Data: map[string]any{"state": ""}})
	if st, _ := obsTaskState(tr, time.Now(), false); st == "review" {
		t.Error("the review ended")
	}
}

func TestReviewPassRunsOncePerHeadWithItsEnvironment(t *testing.T) {
	f := newReviewFix(t)
	f.set(t, "exit 0")
	if f.settle(t) || f.run.Review == nil || f.run.Review.State != reviewPass || f.run.Review.Head != f.head {
		t.Fatalf("pass: %+v", f.run.Review)
	}
	b, _ := os.ReadFile(filepath.Join(f.dir, "env"))
	if got, want := strings.TrimSpace(string(b)), "7 "+f.head+" main T-0001"; got != want {
		t.Errorf("environment %q, want %q", got, want)
	}
	if f.run.Flow != nil || len(f.r.ciJobs()) != 0 {
		t.Errorf("the job and the flow end with the review: %+v", f.run.Flow)
	}
	if f.r.reviewStage(f.run) || f.runs() != 1 {
		t.Errorf("a head with a passing review is not reviewed again: %d runs", f.runs())
	}
	// a new head with its own diff is reviewed anew
	f.git("commit", "-q", "--allow-empty", "-m", "more")
	f.run.Head = f.git("rev-parse", "HEAD")
	if f.settle(t) || f.runs() != 2 {
		t.Errorf("a changed head is reviewed again: %d runs", f.runs())
	}
}

func TestReviewCarriesOverABaseOnlyMerge(t *testing.T) {
	f := newReviewFix(t)
	f.set(t, "exit 0")
	if f.settle(t) {
		t.Fatal("pass expected")
	}
	f.git("checkout", "-q", "-b", "side", "origin/main")
	if err := os.WriteFile(filepath.Join(f.wt, "other"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	f.git("add", "other")
	f.git("commit", "-q", "-m", "main moves")
	f.git("update-ref", "refs/remotes/origin/main", "HEAD")
	f.git("checkout", "-q", "main")
	f.git("merge", "-q", "--no-edit", "side")
	f.run.Head = f.git("rev-parse", "HEAD")
	if f.r.reviewStage(f.run) || f.runs() != 1 || f.run.Review.Head != f.run.Head {
		t.Fatalf("a head that only merged the base in carries the review: %d runs, %+v", f.runs(), f.run.Review)
	}
}

func TestReviewChangesRequestedGoesBackToTheWorker(t *testing.T) {
	f := newReviewFix(t)
	f.set(t, "echo 'rename foo to bar'; exit 10")
	round := f.run.Round
	if !f.settle(t) || f.run.State != Working || f.run.Round != round+1 || f.run.JudgeRounds != 1 {
		t.Fatalf("state %s round %d judge rounds %d", f.run.State, f.run.Round, f.run.JudgeRounds)
	}
	if f.run.Review.State != reviewChanges || !strings.Contains(strings.Join(f.run.History, "\n"), "review changes requested: rename foo to bar") {
		t.Errorf("history %v review %+v", f.run.History, f.run.Review)
	}
	// the same round limit as a judge REJECT
	f2 := newReviewFix(t)
	f2.set(t, "exit 10")
	f2.run.JudgeRounds = cfgInt(f2.r.Store, "judge_rounds_max") - 1
	f2.settle(t)
	if f2.run.State != Failed || !strings.HasPrefix(f2.run.FailReason, "review changes requested") {
		t.Errorf("the round limit fails the run: %s %q", f2.run.State, f2.run.FailReason)
	}
}

func TestReviewInfrastructureFailureRetriedOnceThenHeld(t *testing.T) {
	for name, body := range map[string]string{"exit": "exit 3", "timeout": "sleep 60"} {
		t.Run(name, func(t *testing.T) {
			f := newReviewFix(t)
			f.set(t, body)
			if err := f.s.SetCfg("review_timeout_s", "1"); err != nil {
				t.Fatal(err)
			}
			f.settle(t)
			if f.run.State != Held || !strings.HasPrefix(f.run.MergeHold, gateInfraFailure) || f.run.Review.State != reviewInfra {
				t.Fatalf("held after two failures: %s %q %+v", f.run.State, f.run.MergeHold, f.run.Review)
			}
			if f.runs() != 2 || !infraHeld(f.run) || waiting(f.run) || len(f.r.ciJobs()) != 0 {
				t.Errorf("ran %d times; infra hold %v; jobs %d", f.runs(), infraHeld(f.run), len(f.r.ciJobs()))
			}
		})
	}
}

func TestReviewRestartMidReviewDoesNotRunTwice(t *testing.T) {
	f := newReviewFix(t)
	f.set(t, "while [ ! -f $d/go ]; do sleep 0.05; done; exit 0")
	if !f.r.reviewStage(f.run) {
		t.Fatal("the review runs")
	}
	waitFor(t, "the command to start", func() bool { return f.runs() == 1 })
	f.run.Review = nil // a daemon that lost the run's record of it, and a new one in its place
	r2 := restarted(f.r)
	if !r2.reviewStage(f.run) || f.runs() != 1 || len(r2.ciJobs()) != 1 {
		t.Fatalf("a second job on one head: %d runs, %d jobs", f.runs(), len(r2.ciJobs()))
	}
	if err := os.WriteFile(filepath.Join(f.dir, "go"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	f.r = r2
	if f.settle(t) || f.run.Review.State != reviewPass || f.runs() != 1 {
		t.Fatalf("the one job's result is picked up: %+v, %d runs", f.run.Review, f.runs())
	}
}

func TestProjectReviewIsOwnerReserved(t *testing.T) {
	r, _ := testRunner(t, "")
	r.Env.Actor = "some-agent"
	if err := r.SetProjectReview("www", "true"); err == nil || !strings.Contains(err.Error(), "owner") {
		t.Fatalf("an agent sets the review command: %v", err)
	}
	r.Env.Actor = "owner"
	if err := r.SetProjectReview("www", "true"); err != nil {
		t.Fatal(err)
	}
	if cmd, _ := r.readReviewCmd("www"); cmd != "true" {
		t.Errorf("stored %q", cmd)
	}
	if err := r.SetProjectReview("www", ""); err != nil {
		t.Fatal(err)
	}
	if cmd, _ := r.readReviewCmd("www"); cmd != "" {
		t.Errorf("cleared %q", cmd)
	}
	if err := r.SetProjectReview("nope", "true"); err == nil {
		t.Error("an unknown project")
	}
}

func TestHaftGatherReadsAndDegrades(t *testing.T) {
	r, _ := testRunner(t, "")
	now := time.Date(2026, 12, 18, 9, 0, 0, 0, time.UTC)

	// Unconfigured haft (empty dir, stub Sh returns 0, "") -> not unread.
	hw := gatherHaft(r, ReviewOpts{}, now)
	if hw.Configured || hw.Unread {
		t.Fatalf("empty dir should not be configured or unread: %+v", hw)
	}

	// Configured haft with governing-set, change case, evidence path (congruence 1), drift events, and check exit 1.
	r.Tools.Sh = func(_ string, _ time.Duration, _ []string, argv ...string) (int, string) {
		if len(argv) < 2 || argv[0] != "haft" {
			return 1, "unexpected"
		}
		switch {
		case argv[1] == "decision" && argv[2] == "governing-set":
			return 0, `{"summary":{"conflict_sets":0,"overlap_review_sets":0},"sets":[{"subject_ref":"T-0001","subject_resolution":"explicit_decision_subject_ref","posture":"single_current_authority","operator_required":false,"current_decisions":[{"decision_id":"dec-1","decision_title":"Use KV","status":"active","decision_subject_ref":"T-0001","scope_repair_hint":"use enrich_scope","affected_files":["a.go","b.go"],"claim_lifecycle":{"refresh_due":0}}]}]}`
		case argv[1] == "drift" && argv[2] == "events":
			return 0, `{"events":[{"decision_id":"dec-1"}]}`
		case argv[1] == "check":
			return 1, `{"stale":[],"drifted":[{"decision_id":"dec-1"}],"unassessed":[]}`
		case argv[1] == "change" && argv[2] == "case":
			return 0, `{"choice_result":{"reason":"smallest reversible module","reopen_condition":"breaks"},"evidence_item_refs":["evid-1"],"derived_at":"2026-12-17T10:00:00Z"}`
		case argv[1] == "evidence" && argv[2] == "path":
			return 0, `{"evidence":{"id":"evid-1","verdict":"supports","congruence_level":1,"valid_until":"2027-03-31"},"currentness_window":{"status":"current"}}`
		}
		return 1, "unknown"
	}
	hw = gatherHaft(r, ReviewOpts{HaftDir: t.TempDir()}, now)
	if !hw.Configured || hw.Unread {
		t.Fatalf("expected configured and readable haft: %+v", hw)
	}
	f, ok := hw.ByDecision["dec-1"]
	if !ok {
		t.Fatalf("missing dec-1 in %+v", hw.ByDecision)
	}
	if !f.HasCongruence || f.MinCongruence != 1 || f.DriftCount != 1 || !f.InDrifted || f.ScopeRepairHint == "" || len(f.AffectedFiles) != 2 {
		t.Fatalf("unexpected haft facts: %+v", f)
	}

	// Failing haft binary degrades to Unread=true.
	r.Tools.Sh = func(_ string, _ time.Duration, _ []string, _ ...string) (int, string) {
		return 127, "haft: command not found"
	}
	hw = gatherHaft(r, ReviewOpts{HaftDir: t.TempDir()}, now)
	if !hw.Unread {
		t.Fatalf("expected Unread=true on haft failure: %+v", hw)
	}
}

func TestScoreItemTable(t *testing.T) {
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	lastOwner := now.Add(-48 * time.Hour)

	cases := []struct {
		name     string
		cand     reviewCandidate
		hf       haftDecisionFacts
		wantTier string
		minScore int
		wantTerm string
	}{
		{
			name: "T0 owner boundary with guard test",
			cand: reviewCandidate{
				OwnerBoundary:                true,
				ChangedProtectionOrGuardTest: true,
				At:                           now.Add(-time.Hour),
			},
			wantTier: "T0",
			minScore: 80,
			wantTerm: "ownerBoundary",
		},
		{
			name: "T1 budget without reason scores +10 confidenceGap and +10 money",
			cand: reviewCandidate{
				IsBudgetOrMoneyCfg: true,
				USDDelta:           13,
				NeedsReason:        true,
				Reason:             "",
				At:                 now.Add(-time.Hour),
			},
			wantTier: "T1",
			minScore: 33, // 13+10 money + 2 age + 10 confidenceGap = 35
			wantTerm: "confidenceGap",
		},
		{
			name: "T1 budget with reason scores 20 less than without reason",
			cand: reviewCandidate{
				IsBudgetOrMoneyCfg: true,
				USDDelta:           13,
				NeedsReason:        true,
				Reason:             "T-0001 needs a 25-minute judge",
				At:                 now.Add(-time.Hour),
			},
			wantTier: "T1",
			minScore: 15,
			wantTerm: "money",
		},
		{
			name: "T2 boss merge",
			cand: reviewCandidate{
				IsBossMerge:   true,
				AffectedTasks: 1,
				At:            now.Add(-time.Hour),
			},
			wantTier: "T2",
			minScore: 7,
			wantTerm: "blast",
		},
		{
			name: "T3 haft congruence 1 and drift",
			cand: reviewCandidate{
				Kind: "haft",
				At:   now.Add(-time.Hour),
			},
			hf: haftDecisionFacts{
				HasCongruence: true,
				MinCongruence: 1,
				DriftCount:    1,
			},
			wantTier: "T3",
			minScore: 20,
			wantTerm: "drift",
		},
		{
			name: "T4 routine reserve",
			cand: reviewCandidate{
				Kind:          "boss-decision",
				AffectedTasks: 1,
				At:            now.Add(-time.Hour),
			},
			wantTier: "T4",
			minScore: 5,
			wantTerm: "blast",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tier, _, score, why := scoreItem(tc.cand, tc.hf, now, lastOwner)
			if tier != tc.wantTier {
				t.Fatalf("tier = %s, want %s", tier, tc.wantTier)
			}
			if score < tc.minScore {
				t.Fatalf("score = %d, want >= %d (why=%+v)", score, tc.minScore, why)
			}
			found := false
			for _, w := range why {
				if w.Term == tc.wantTerm {
					found = true
				}
			}
			if !found {
				t.Fatalf("why %+v missing term %q", why, tc.wantTerm)
			}
		})
	}
}

func TestRunnerReviewFixturesAndAck(t *testing.T) {
	r, sq := testRunner(t, "")
	_ = sq.SetCfg("auto_revert", "on")
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)

	// Seed 5 decisions: T0 owner-boundary, T1 budget, T2 boss merge, T3 haft congruence 1 + drift, T4 routine reserve.
	writeBossEvent(t, r, now.Add(-5*time.Hour), "boss.decision", "T-0010", map[string]any{
		"command": "guard rule", "by": BossName, "reason": "zz-test guard tweak",
	})
	writeBossEvent(t, r, now.Add(-4*time.Hour), "boss.decision", "T-0011", map[string]any{
		"command": "task budget", "by": BossName, "old": 5.0, "new": 18.0, "reason": "zz-test needs 25-minute judge",
	})
	writeBossEvent(t, r, now.Add(-3*time.Hour), "boss.decision", "T-0012", map[string]any{
		"command": "merge", "by": BossName, "reason": "zz-test tier hold approved",
	})
	writeBossEvent(t, r, now.Add(-2*time.Hour), "boss.decision", "T-0013", map[string]any{
		"command": "task update --reserve", "by": BossName, "reason": "zz-test owner finishes by hand",
	})

	r.Tools.Sh = func(_ string, _ time.Duration, _ []string, argv ...string) (int, string) {
		switch {
		case argv[1] == "decision" && argv[2] == "governing-set":
			return 0, `{"sets":[{"subject_ref":"T-0014","current_decisions":[{"decision_id":"dec-t3","decision_title":"Use X","status":"active","decision_subject_ref":"T-0014"}]}]}`
		case argv[1] == "drift" && argv[2] == "events":
			return 0, `{"events":[{"decision_id":"dec-t3"}]}`
		case argv[1] == "check":
			return 0, `{"stale":[],"drifted":[],"unassessed":[]}`
		case argv[1] == "change" && argv[2] == "case":
			return 0, `{"choice_result":{"reason":"good"},"evidence_item_refs":["ev-1"],"derived_at":"2026-12-18T10:00:00Z"}`
		case argv[1] == "evidence" && argv[2] == "path":
			return 0, `{"evidence":{"id":"ev-1","verdict":"supports","congruence_level":1,"valid_until":"2027-03-31"},"currentness_window":{"status":"current"}}`
		}
		return 1, ""
	}

	rev, err := r.Review(ReviewOpts{HaftDir: t.TempDir(), Now: now})
	if err != nil {
		t.Fatal(err)
	}
	if len(rev.Items) != 5 {
		t.Fatalf("got %d items, want 5: %+v", len(rev.Items), rev.Items)
	}
	wantTiers := []string{"T0", "T1", "T2", "T3", "T4"}
	for i, wt := range wantTiers {
		if rev.Items[i].Tier != wt {
			t.Errorf("item %d tier = %s, want %s (id=%s)", i, rev.Items[i].Tier, wt, rev.Items[i].ID)
		}
	}

	// Verify JSON shape.
	b, err := json.Marshal(rev)
	if err != nil || !json.Valid(b) {
		t.Fatalf("invalid json: %v", err)
	}

	// Boss cannot ack T0 without owner words, but can ack T4.
	if err := sq.AgentLive(BossName, BossName, BossName, "", "", "deepseek-v4.1-flash", "sid-1", "/tmp", "{}"); err != nil {
		t.Fatal(err)
	}
	r.Env.Actor = BossName
	if _, err := r.ReviewAck(rev.Items[0].ID, "ok", now); err == nil {
		t.Fatal("boss should not ack T0 without owner words")
	}
	if _, err := r.ReviewAck(rev.Items[4].ID, "routine", now); err != nil {
		t.Fatalf("boss ack T4 failed: %v", err)
	}

	// Default Review hides acked T4; All=true shows it.
	rev2, err := r.Review(ReviewOpts{HaftDir: t.TempDir(), Now: now})
	if err != nil {
		t.Fatal(err)
	}
	if len(rev2.Items) != 4 {
		t.Fatalf("after ack got %d items, want 4", len(rev2.Items))
	}
	revAll, err := r.Review(ReviewOpts{HaftDir: t.TempDir(), All: true, Now: now})
	if err != nil {
		t.Fatal(err)
	}
	if len(revAll.Items) != 5 {
		t.Fatalf("with All=true got %d items, want 5", len(revAll.Items))
	}
}
