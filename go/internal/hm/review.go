package hm

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"factory/go/internal/shlex"
)

// A project's review stage (`hivemill project review`): an optional command, such as a headless second reviewer, that
// the runner runs after the gate passed and before the judge starts, on the gated head, on the run's machine, in a
// fresh detached checkout of that head. It is one of the local CI jobs (localjob.go): detached, never inside a daemon
// pass, found again by a later pass or a restarted daemon, and killed at review_timeout_s. The command's environment holds HIVEMILL_PR (the PR number), HIVEMILL_PR_URL, HIVEMILL_HEAD,
// HIVEMILL_BASE and HIVEMILL_TASK. Its exit code decides:
//
//	0                    pass: the judge starts.
//	reviewChangesExit    changes requested: the output tail goes back to the worker as a judge REJECT does, and counts
//	                     against the same round limit (judge_rounds_max).
//	anything else        an infrastructure failure, and so is a run past review_timeout_s (the job ends with exit 124):
//	                     retried once with a new job, then the run is held with the gate-infrastructure reason.
//
// The result is recorded per head (Run.Review). A head that only merged the base branch in since a passing review
// carries it (mainMergeOnly, as an owner approval does); any other new head is reviewed anew. A project without a
// review command has no stage.

// reviewChangesExit is the exit code of a review command that asks for changes.
const reviewChangesExit = 10

// States of ReviewState.
const (
	reviewRunning = "running" // the job is queued or runs (the run shows as waiting on review)
	reviewPass    = "pass"
	reviewChanges = "changes"
	reviewInfra   = "infra" // two infrastructure failures: the run is held
)

// ReviewState is the review stage's record on one head (Run.Review).
type ReviewState struct {
	Head  string
	State string
	Since string // RFC 3339: when the command started
	Tries int    // infrastructure failures on this head
	Note  string `json:",omitempty"`
}

func (v *ReviewState) String() string {
	if v == nil {
		return ""
	}
	s := fmt.Sprintf("review %s on head %.12s", v.State, v.Head)
	if v.Since != "" {
		s += " since " + v.Since
	}
	return s
}

// hasReviewCmd reports whether the projects table has the review_cmd column.
func hasReviewCmd(db *sql.DB) (bool, error) {
	var n int
	err := db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('projects') WHERE name='review_cmd'`).Scan(&n)
	return n > 0, err
}

// addReviewCmd adds projects.review_cmd (empty = no review stage) when it is missing.
func addReviewCmd(db *sql.DB) error {
	if ok, err := hasReviewCmd(db); err != nil || ok {
		return err
	}
	_, err := db.Exec(`ALTER TABLE projects ADD COLUMN review_cmd TEXT NOT NULL DEFAULT ''`)
	if err != nil && strings.Contains(err.Error(), "duplicate column") {
		return nil
	}
	return err
}

// readReviewCmd is the project's review command ("" when it has none, or the DB has no column for it yet).
func (r *Runner) readReviewCmd(project string) (string, error) {
	s, ok := r.Store.(*SQLite)
	if !ok || project == "" {
		return "", nil
	}
	if have, err := hasReviewCmd(s.db); err != nil || !have {
		return "", err
	}
	var cmd string
	if err := s.db.QueryRow(`SELECT review_cmd FROM projects WHERE id=?`, project).Scan(&cmd); errors.Is(err, sql.ErrNoRows) {
		return "", nil
	} else if err != nil {
		return "", err
	}
	return strings.TrimSpace(cmd), nil
}

// SetProjectReview sets the review command of an existing project (`hivemill project review`); an empty command
// removes the stage. Like the gate it is owner-reserved: an agent needs the owner's words. It emits
// project.review_changed with the old and new command.
func (r *Runner) SetProjectReview(project, cmd string) error {
	if r.OwnerWords == "" && (r.Env.AgentSession || (r.Env.Actor != "" && r.Env.Actor != "owner")) {
		return fmt.Errorf("%w: project review is the owner's: run it from the owner's shell, or from the boss with --owner-words 'EXACT WORDS'", ErrRefused)
	}
	cmd = strings.TrimSpace(cmd)
	if strings.Contains(cmd, "\n") {
		return fmt.Errorf("%w: the review command is one line", ErrRefused)
	}
	s, err := r.sq()
	if err != nil {
		return err
	}
	if err := addReviewCmd(s.db); err != nil {
		return err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// write first, as SetProjectGate does: a read-then-write transaction fails at once when the daemon commits between
	if _, err := tx.Exec(`UPDATE projects SET review_cmd=review_cmd WHERE id=?`, project); err != nil {
		return err
	}
	var old string
	if err := tx.QueryRow(`SELECT review_cmd FROM projects WHERE id=?`, project).Scan(&old); errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: no project %s (`hivemill project add`)", ErrRefused, project)
	} else if err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE projects SET review_cmd=? WHERE id=?`, cmd, project); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if err := r.Log.Emit("project.review_changed", nil, Event{Project: project, Data: map[string]any{"old": old, "new": cmd}}); err != nil {
		return fmt.Errorf("the review command of %s changed, but its event was not written: %w", project, err)
	}
	return nil
}

var prNumberRe = regexp.MustCompile(`/pull/(\d+)`)

// reviewStage makes sure run.Head has a passing review when the project has a review command. It reports whether the
// judge must not start now: the review job runs, failed, asked for changes or the run is held. It never waits.
func (r *Runner) reviewStage(run *Run) bool {
	if run.Eval {
		return false
	}
	cmd, err := r.readReviewCmd(run.Project)
	if err != nil {
		run.MergeHold = "the judge waits: cannot read the project's review command: " + firstLine(err.Error())
		return true
	}
	if cmd == "" {
		return false
	}
	head, rv := run.Head, run.Review
	if rv != nil && rv.State == reviewPass {
		if rv.Head == head {
			return false
		}
		// a head that only merged the base in carries the review, as it carries an owner approval (mainMergeOnly)
		if ok, _ := r.mainMergeOnly(run, rv.Head, head); ok {
			_ = r.Log.Emit("review.carried", run, Event{Data: map[string]any{"from": rv.Head, "head": head}})
			rv.Head = head
			return false
		}
	}
	if rv == nil || rv.Head != head || rv.State != reviewRunning {
		rv = &ReviewState{Head: head, State: reviewRunning, Since: nowISO()}
		run.Review = rv
	}
	if run.Flow == nil || run.Flow.State != FlowReview || run.Flow.Head != head {
		r.enterFlow(run, FlowReview, head) // shown by `run status` and the task list while the job runs
	}
	limit := time.Duration(cfgInt(r.Store, "review_timeout_s")) * time.Second
	pr := ""
	if m := prNumberRe.FindStringSubmatch(run.PRURL); m != nil {
		pr = m[1]
	}
	env := fmt.Sprintf("export HIVEMILL_PR=%s HIVEMILL_PR_URL=%s HIVEMILL_HEAD=%s HIVEMILL_BASE=%s HIVEMILL_TASK=%s; ",
		shlex.Quote(pr), shlex.Quote(run.PRURL), shlex.Quote(head), shlex.Quote(or(run.Base, "main")), shlex.Quote(run.Task))
	for {
		if r.stopTotalBudget(run) {
			return true
		}
		rc, text, done, err := r.reviewJob(run, head, env+cmd, limit)
		if !done {
			why := "waiting on review since " + rv.Since
			if err != nil { // the job's machine does not answer: nothing is known, so it is not counted
				why += " (" + firstLine(err.Error()) + ")"
			}
			run.MergeHold = why
			return true
		}
		if err == nil && rc == 0 {
			r.enterFlow(run, "", "")
			_ = r.Log.Emit("review.ran", run, Event{Data: map[string]any{"head": head, "rc": rc}})
			run.Review = &ReviewState{Head: head, State: reviewPass, Since: rv.Since}
			run.MergeHold = ""
			return false
		}
		r.enterFlow(run, "", "")
		_ = r.Log.Emit("review.ran", run, Event{Data: map[string]any{"head": head, "rc": rc}})
		if err == nil && rc == reviewChangesExit {
			return r.reviewChanges(run, head, text)
		}
		why := fmt.Sprintf("the review command exited %d (limit %ds): %s", rc, int(limit.Seconds()), firstLine(lastLines(text, 3)))
		if err != nil {
			why = "the review job failed: " + firstLine(err.Error())
		}
		rv.Tries++
		run.History = append(run.History, fmt.Sprintf("round %d: review infrastructure failure %d: %s", run.Round, rv.Tries, truncate(why, 300)))
		rv.Note = truncate(why, 300)
		if rv.Tries >= 2 {
			rv.State = reviewInfra
			r.gateHold(run, fmt.Sprintf("%s: the review command failed twice on head %.12s: %s", gateInfraFailure, head, firstLine(why)))
			return true
		}
		rv.Since = nowISO() // the one retry: a new job
		r.enterFlow(run, FlowReview, head)
	}
}

// reviewJob is one look at the review job of (run, head): it is made and queued when there is none, then every look
// moves the scheduler on. done is false while the job waits or runs (err then says a machine did not answer). With
// done, rc and the combined stdout and stderr of the command are its result, or err says why it gave none.
func (r *Runner) reviewJob(run *Run, head, cmd string, limit time.Duration) (rc int, text string, done bool, err error) {
	l := r.lock("localci", true)
	if l == nil {
		return 0, "", true, errors.New("cannot lock the local CI jobs")
	}
	defer l.Close()
	var job *ciJob
	for _, j := range r.ciJobs() {
		switch {
		case j.Task != run.Task || !j.Review:
		case j.unresolvedStart():
			return 0, "", false, j.startPending()
		case j.Head != head || j.Dropped || j.StartFailed:
			r.dropCIJob(j) // another head's job has no use any more
		default:
			job = j
		}
	}
	if job == nil {
		logdir := r.logDir(run)
		_ = os.MkdirAll(logdir, 0o700)
		job = r.newCIJob(run, head, cmd, limit, logdir)
		job.Review = true
		job.Dir = filepath.Join(logdir, "review-"+fmt.Sprintf("%.12s", head))
		if run.cloned() {
			job.Checkout = path.Join(remoteBase(job.RemoteHome), "gate", job.key())
			job.RDir = job.Checkout + ".job"
		}
		r.jobPlace(job, nil).git(job.Clone, "fetch", "-q", "origin", run.Branch)
		if err := r.saveCIJob(job); err != nil {
			return 0, "", true, err
		}
	}
	if err := r.scheduleCIJobs()[job.key()]; err != nil {
		if errors.Is(err, errLocalCIMachine) {
			return 0, "", false, err
		}
		r.forgetCIJob(job) // its owner has read why
		return 0, "", true, err
	}
	for _, j := range r.ciJobs() {
		if j.key() != job.key() {
			continue
		}
		st, code, err := r.ciJobState(j)
		switch {
		case err != nil:
			return 0, "", false, err
		case st == jobFailed:
			r.forgetCIJob(j)
			return 0, "", true, errors.New(j.Failed)
		case st != jobDone:
			return 0, "", false, nil
		}
		var b []byte
		if j.Machine == "" {
			b, err = os.ReadFile(filepath.Join(j.Dir, "gate-cmd.log"))
		} else if b, err = r.jobPlace(j, nil).read(path.Join(j.RDir, "log")); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return 0, "", false, fmt.Errorf("%w: %w", errLocalCIMachine, err)
		}
		text = strings.ReplaceAll(string(b), j.Checkout, "<checkout>")
		_ = writeScrubbedLog(filepath.Join(r.logDir(run), "review.log"), []byte(text))
		r.dropCIJob(j)
		return code, ScrubSecrets(text), true, nil
	}
	return 0, "", true, errors.New("the review job record is gone")
}

// reviewChanges sends the review's output tail back to the worker, as a judge REJECT does, and counts the round
// against judge_rounds_max.
func (r *Runner) reviewChanges(run *Run, head, text string) bool {
	tail := truncate(strings.TrimSpace(lastLines(text, 60)), 6000)
	run.Review = &ReviewState{Head: head, State: reviewChanges, Since: run.Review.Since, Note: truncate(tail, 300)}
	run.JudgeRounds++
	run.History = append(run.History, fmt.Sprintf("round %d: review changes requested: %s", run.Round, truncate(tail, 300)))
	if run.JudgeRounds >= cfgInt(r.Store, "judge_rounds_max") {
		r.fail(run, fmt.Sprintf("review changes requested x%d: %s", run.JudgeRounds, truncate(tail, 300)))
		return true
	}
	r.resumeAs(run, "judge", "The outside review asked for changes. Fix these, then "+pushAndStop+". Its output:\n"+tail)
	run.IdleNudges = 0
	return true
}

// --- Ranked decision-review queue (`hivemill review`) ---

// ReviewOpts configures Runner.Review.
type ReviewOpts struct {
	Project string
	Limit   int       // max items returned; <= 0 returns all
	HaftDir string    // override dir for haft; "" uses r.Env.Home
	All     bool      // include reviewed items
	From    time.Time // optional [From, To) filter on timestamped items
	To      time.Time
	Now     time.Time // deterministic clock for tests; zero uses time.Now()
}

// Review is the ranked decision-review queue returned by Runner.Review.
type Review struct {
	GeneratedAt string       `json:"generated_at"`
	Haft        string       `json:"haft,omitempty"` // "ok", "unread", or ""
	Items       []ReviewItem `json:"items"`
}

// ReviewWhy is one scoring term that contributed to an item's score.
type ReviewWhy struct {
	Term   string `json:"term"`
	Points int    `json:"points"`
}

// ReviewEvidence is one supporting reference for a decision.
type ReviewEvidence struct {
	Ref    string `json:"ref"`
	Source string `json:"source"`
	Detail string `json:"detail,omitempty"`
}

// ReviewItem is one ranked model-made decision for human review.
type ReviewItem struct {
	ID         string            `json:"id"`
	Tier       string            `json:"tier"`
	TierName   string            `json:"tier_name"`
	Score      int               `json:"score"`
	Kind       string            `json:"kind"`
	Subject    string            `json:"subject"`
	Project    string            `json:"project,omitempty"`
	Summary    string            `json:"summary"`
	At         string            `json:"at"`
	Why        []ReviewWhy       `json:"why"`
	Decision   string            `json:"decision"`
	Reason     string            `json:"reason"`
	Evidence   []ReviewEvidence  `json:"evidence"`
	Action     string            `json:"action"`
	Reversible bool              `json:"reversible"`
	Reviewed   bool              `json:"reviewed,omitempty"`
	ReviewedAt string            `json:"reviewed_at,omitempty"`
	Links      map[string]string `json:"links,omitempty"`
	atTime     time.Time
}

type haftDecisionFacts struct {
	DecisionID             string
	Title                  string
	Status                 string
	SubjectRef             string
	ScopeRepairHint        string
	AffectedFiles          []string
	RefreshDueClaims       int
	OperatorRequired       bool
	MissingExplicitSubject bool
	HasConflict            bool
	HasOverlap             bool
	DriftCount             int
	InStale                bool
	InDrifted              bool
	InUnassessed           bool
	HasCongruence          bool
	MinCongruence          int
	Expired                bool
	NonSupporting          bool
	ChoiceReason           string
	ReopenCondition        string
	EvidenceRefs           []string
	DerivedAt              string
	EvidenceDetails        []ReviewEvidence
}

type haftWorld struct {
	Configured bool
	Unread     bool
	ByDecision map[string]haftDecisionFacts
	BySubject  map[string][]haftDecisionFacts
}

func gatherHaft(r *Runner, opts ReviewOpts, now time.Time) haftWorld {
	w := haftWorld{
		ByDecision: map[string]haftDecisionFacts{},
		BySubject:  map[string][]haftDecisionFacts{},
	}
	if r == nil || r.Tools.Sh == nil {
		return w
	}
	dir := or(strings.TrimSpace(opts.HaftDir), r.Env.Home)
	if dir == "" {
		return w
	}
	fi, statErr := os.Lstat(filepath.Join(dir, ".haft"))
	if opts.HaftDir == "" && errors.Is(statErr, fs.ErrNotExist) {
		return w
	}
	if fi != nil && fi.Mode()&os.ModeSymlink != 0 {
		w.Configured = true
		w.Unread = true
		return w
	}
	rc, out := r.Tools.Sh(dir, 10*time.Second, nil, "haft", "decision", "governing-set", "--json")
	if rc == 0 && strings.TrimSpace(out) == "" {
		if opts.HaftDir == "" && errors.Is(statErr, fs.ErrNotExist) {
			return w
		}
		w.Configured = true
		w.Unread = true
		return w
	}
	w.Configured = true
	if rc != 0 {
		w.Unread = true
		return w
	}
	var gov struct {
		Summary struct {
			ConflictSets      int `json:"conflict_sets"`
			OverlapReviewSets int `json:"overlap_review_sets"`
		} `json:"summary"`
		Sets []struct {
			SubjectRef        string `json:"subject_ref"`
			SubjectResolution string `json:"subject_resolution"`
			Posture           string `json:"posture"`
			OperatorRequired  bool   `json:"operator_required"`
			CurrentDecisions  []struct {
				DecisionID                string   `json:"decision_id"`
				DecisionTitle             string   `json:"decision_title"`
				Status                    string   `json:"status"`
				DecisionSubjectRef        string   `json:"decision_subject_ref"`
				DecisionSubjectResolution string   `json:"decision_subject_resolution"`
				ScopeRepairHint           string   `json:"scope_repair_hint"`
				AffectedFiles             []string `json:"affected_files"`
				ClaimLifecycle            struct {
					RefreshDue int `json:"refresh_due"`
				} `json:"claim_lifecycle"`
			} `json:"current_decisions"`
		} `json:"sets"`
	}
	if err := json.Unmarshal([]byte(out), &gov); err != nil {
		w.Unread = true
		return w
	}

	// Read drift events.
	driftByDec := map[string]int{}
	if drc, dout := r.Tools.Sh(dir, 10*time.Second, nil, "haft", "drift", "events", "--json"); drc != 0 {
		w.Unread = true
	} else {
		var drift struct {
			Events []struct {
				DecisionID        string   `json:"decision_id"`
				ImpactedDecisions []string `json:"impacted_decisions"`
				BearerRef         string   `json:"bearer_ref"`
			} `json:"events"`
		}
		if json.Unmarshal([]byte(dout), &drift) != nil {
			w.Unread = true
		} else {
			for _, ev := range drift.Events {
				if ev.DecisionID != "" {
					driftByDec[ev.DecisionID]++
				}
				for _, id := range ev.ImpactedDecisions {
					if id != "" {
						driftByDec[id]++
					}
				}
				if ev.BearerRef != "" {
					driftByDec[ev.BearerRef]++
				}
			}
		}
	}

	// Read haft check (exit 0 clean, exit 1 findings).
	staleSet, driftedSet, unassessedSet := map[string]bool{}, map[string]bool{}, map[string]bool{}
	if crc, cout := r.Tools.Sh(dir, 10*time.Second, nil, "haft", "check", "--json"); crc != 0 && crc != 1 {
		w.Unread = true
	} else {
		var chk struct {
			Stale      []json.RawMessage `json:"stale"`
			Drifted    []json.RawMessage `json:"drifted"`
			Unassessed []json.RawMessage `json:"unassessed"`
		}
		if json.Unmarshal([]byte(cout), &chk) != nil {
			w.Unread = true
		} else {
			collectCheckRefs(chk.Stale, staleSet)
			collectCheckRefs(chk.Drifted, driftedSet)
			collectCheckRefs(chk.Unassessed, unassessedSet)
		}
	}

	today := now.UTC().Format("2006-01-02")
	for _, set := range gov.Sets {
		hasConflict := gov.Summary.ConflictSets > 0 || strings.Contains(set.Posture, "conflict")
		hasOverlap := gov.Summary.OverlapReviewSets > 0 || len(set.CurrentDecisions) > 1 || strings.Contains(set.Posture, "overlap")
		for _, dec := range set.CurrentDecisions {
			if dec.DecisionID == "" {
				continue
			}
			subj := or(dec.DecisionSubjectRef, set.SubjectRef)
			f := haftDecisionFacts{
				DecisionID:             dec.DecisionID,
				Title:                  dec.DecisionTitle,
				Status:                 dec.Status,
				SubjectRef:             subj,
				ScopeRepairHint:        dec.ScopeRepairHint,
				AffectedFiles:          slices.Clone(dec.AffectedFiles),
				RefreshDueClaims:       dec.ClaimLifecycle.RefreshDue,
				OperatorRequired:       set.OperatorRequired,
				MissingExplicitSubject: set.SubjectResolution == "missing_explicit_subject" || dec.DecisionSubjectResolution == "missing_explicit_subject",
				HasConflict:            hasConflict,
				HasOverlap:             hasOverlap,
				DriftCount:             driftByDec[dec.DecisionID] + driftByDec[subj],
				InStale:                staleSet[dec.DecisionID],
				InDrifted:              driftedSet[dec.DecisionID],
				InUnassessed:           unassessedSet[dec.DecisionID],
			}
			if crc, cout := r.Tools.Sh(dir, 10*time.Second, nil, "haft", "change", "case", dec.DecisionID, "--json"); crc != 0 {
				w.Unread = true
			} else {
				var cc struct {
					ChoiceResult struct {
						Reason          string `json:"reason"`
						ReopenCondition string `json:"reopen_condition"`
					} `json:"choice_result"`
					EvidenceItemRefs []string `json:"evidence_item_refs"`
					DerivedAt        string   `json:"derived_at"`
				}
				if json.Unmarshal([]byte(cout), &cc) != nil {
					w.Unread = true
				} else {
					f.ChoiceReason = cc.ChoiceResult.Reason
					f.ReopenCondition = cc.ChoiceResult.ReopenCondition
					f.EvidenceRefs = cc.EvidenceItemRefs
					f.DerivedAt = cc.DerivedAt
				}
			}
			for _, evidRef := range f.EvidenceRefs {
				if staleSet[evidRef] {
					f.InStale = true
				}
				if driftedSet[evidRef] {
					f.InDrifted = true
				}
				if unassessedSet[evidRef] {
					f.InUnassessed = true
				}
				if erc, eout := r.Tools.Sh(dir, 10*time.Second, nil, "haft", "evidence", "path", dec.DecisionID, evidRef, "--json"); erc != 0 {
					w.Unread = true
				} else {
					var ep struct {
						Evidence struct {
							ID              string `json:"id"`
							Verdict         string `json:"verdict"`
							CongruenceLevel *int   `json:"congruence_level"`
							ValidUntil      string `json:"valid_until"`
						} `json:"evidence"`
						CurrentnessWindow struct {
							Status string `json:"status"`
						} `json:"currentness_window"`
					}
					if json.Unmarshal([]byte(eout), &ep) != nil {
						w.Unread = true
						continue
					}
					detail := ""
					if ep.Evidence.CongruenceLevel != nil {
						c := *ep.Evidence.CongruenceLevel
						if !f.HasCongruence || c < f.MinCongruence {
							f.MinCongruence = c
						}
						f.HasCongruence = true
						detail = fmt.Sprintf("congruence %d", c)
					}
					if ep.Evidence.Verdict != "" && ep.Evidence.Verdict != "supports" {
						f.NonSupporting = true
						if detail != "" {
							detail += ", "
						}
						detail += "verdict " + ep.Evidence.Verdict
					}
					if ep.CurrentnessWindow.Status == "expired" || (ep.Evidence.ValidUntil != "" && ep.Evidence.ValidUntil < today) {
						f.Expired = true
						if detail != "" {
							detail += ", "
						}
						detail += "expired " + ep.Evidence.ValidUntil
					}
					f.EvidenceDetails = append(f.EvidenceDetails, ReviewEvidence{
						Ref:    evidRef,
						Source: "haft",
						Detail: detail,
					})
				}
			}
			w.ByDecision[dec.DecisionID] = f
			if subj != "" {
				w.BySubject[subj] = append(w.BySubject[subj], f)
			}
		}
	}
	return w
}

func collectCheckRefs(items []json.RawMessage, dst map[string]bool) {
	for _, raw := range items {
		var s string
		if json.Unmarshal(raw, &s) == nil && s != "" {
			dst[s] = true
			continue
		}
		var obj map[string]any
		if json.Unmarshal(raw, &obj) == nil {
			for _, k := range []string{"decision_id", "id", "ref", "evidence_id", "artifact_ref"} {
				if v, _ := obj[k].(string); v != "" {
					dst[v] = true
				}
			}
		}
	}
}

type reviewCandidate struct {
	ID                         string
	Kind                       string
	Subject                    string
	Project                    string
	Summary                    string
	Decision                   string
	Reason                     string
	Action                     string
	Reversible                 bool
	At                         time.Time
	Evidence                   []ReviewEvidence
	Links                      map[string]string
	AffectedFiles              []string
	AffectedTasks              int
	USDDelta                   float64
	UnpricedSpend              bool
	NeedsReason                bool
	OwnerBoundary              bool
	ChangedProtectionOrGuardTest bool
	IsBudgetOrMoneyCfg         bool
	T3AutoMerge                bool
	NonRevertibleMerge         bool
	NoRevertPath               bool
	IsJudgeMerge               bool
	RiskyOrT3                  bool
	IsBossMerge                bool
	IsMergeNote                bool
	IsOwnerProposalAsk         bool
	JudgeVerdictInvalid        bool
	HaftDegradedDiagnostic     bool
}

func (r *Runner) gatherCandidates(hw haftWorld) (candidates []reviewCandidate, lastOwnerSaid time.Time, reviewed map[string]string) {
	reviewed = map[string]string{}
	runsByTask := map[string]Run{}
	if r.Store != nil {
		if runs, err := r.Store.Runs(); err == nil {
			for _, run := range runs {
				runsByTask[run.Task] = run
			}
		}
	}

	taskProject := func(task string) string {
		if run, ok := runsByTask[task]; ok && run.Project != "" {
			return run.Project
		}
		if r.Store != nil && task != "" {
			if t, err := r.Store.Task(task); err == nil && t != nil {
				return t.Project
			}
		}
		return ""
	}

	unpricedByTask := map[string]bool{}
	pricedByTask := map[string]bool{}
	autoRevertOn := r.Store != nil && r.Store.Cfg("auto_revert") == "on"
	autoRevertExplicitOff := false
	standingByTask := map[string]int64{}

	sq, sqErr := r.sq()
	if sqErr == nil && sq != nil && sq.db != nil {
		rows, err := sq.db.Query(`SELECT id, reviewed FROM hm_decision_reviews`)
		if err == nil {
			defer rows.Close()
			for rows.Next() {
				var id, ts string
				if rows.Scan(&id, &ts) == nil && id != "" {
					reviewed[id] = ts
				}
			}
		}
		var arVal string
		if sq.db.QueryRow(`SELECT value FROM hm_config WHERE key='auto_revert'`).Scan(&arVal) == nil && arVal == "off" {
			autoRevertExplicitOff = true
		}
		uRows, err := sq.db.Query(`SELECT task, COUNT(*), SUM(CASE WHEN usd IS NULL THEN 1 ELSE 0 END) FROM hm_session_usage GROUP BY task`)
		if err == nil {
			defer uRows.Close()
			for uRows.Next() {
				var t string
				var cnt, nullCnt int
				if uRows.Scan(&t, &cnt, &nullCnt) == nil && t != "" {
					if cnt > 0 && nullCnt == 0 {
						pricedByTask[t] = true
					} else if nullCnt > 0 {
						unpricedByTask[t] = true
					}
				}
			}
		}
		for t, run := range runsByTask {
			if run.Round > 0 && !pricedByTask[t] {
				unpricedByTask[t] = true
			}
		}
		sRows, err := sq.db.Query(`SELECT id, tasks FROM hm_standing_approvals`)
		if err == nil {
			defer sRows.Close()
			for sRows.Next() {
				var id int64
				var tasksJSON string
				if sRows.Scan(&id, &tasksJSON) == nil {
					var ts []string
					if json.Unmarshal([]byte(tasksJSON), &ts) == nil {
						for _, t := range ts {
							standingByTask[t] = id
						}
					}
				}
			}
		}
	}

	evs, _ := r.Log.Read()
	seenBossKey := map[string]int{}
	seenBudgetTask := map[string]bool{}
	seenMergeTask := map[string]bool{}

	for idx, e := range evs {
		at, err := time.Parse(time.RFC3339, e.TS)
		if err != nil {
			at = time.Time{}
		}
		if e.Event == "owner.said" && !at.IsZero() && at.After(lastOwnerSaid) {
			lastOwnerSaid = at
		}
		by, _ := e.Data["by"].(string)
		if by == "owner" || by == ownerViaBoss {
			continue
		}
		if sha, _ := e.Data["sha256"].(string); sha != "" && e.Event != "owner.said" {
			continue
		}
		switch e.Event {
		case "boss.decision":
			if by != BossName && e.Role != BossName {
				continue
			}
			cmd, _ := e.Data["command"].(string)
			reason, _ := e.Data["reason"].(string)
			subj := or(e.TaskID, or(e.Project, strData(e.Data, "key")))
			if subj == "" {
				subj = cmd
			}
			proj := or(e.Project, taskProject(e.TaskID))
			c := reviewCandidate{
				ID:            fmt.Sprintf("boss-%s-%s-%d", sanitizeID(cmd), sanitizeID(subj), idx),
				Kind:          "boss-decision",
				Subject:       subj,
				Project:       proj,
				Summary:       fmt.Sprintf("boss %s %s", cmd, subj),
				Decision:      fmt.Sprintf("boss ran %s on %s", cmd, subj),
				Reason:        reason,
				Action:        "accept, or review in boss chat",
				Reversible:    true,
				At:            at,
				NeedsReason:   true,
				AffectedTasks: boolInt(e.TaskID != ""),
				Evidence:      []ReviewEvidence{{Ref: "events.jsonl:boss.decision", Source: "events"}},
				Links:         map[string]string{"events": "boss.decision"},
			}
			classifyBossCommand(&c, cmd, e.Data, autoRevertOn, autoRevertExplicitOff)
			if e.TaskID != "" && unpricedByTask[e.TaskID] {
				c.UnpricedSpend = true
			}
			key := tsKey(e.TS) + "|" + subj + "|" + cmd
			seenBossKey[key] = len(candidates)
			if cmd == "task budget" && e.TaskID != "" {
				seenBudgetTask[e.TaskID] = true
			}
			if cmd == "merge" && e.TaskID != "" {
				seenMergeTask[e.TaskID] = true
			}
			candidates = append(candidates, c)

		case "ci_gate.boss_retry":
			if by != BossName {
				continue
			}
			reason, _ := e.Data["reason"].(string)
			head, _ := e.Data["head"].(string)
			c := reviewCandidate{
				ID:            fmt.Sprintf("gate-retry-%s-%d", sanitizeID(e.TaskID), idx),
				Kind:          "gate-retry",
				Subject:       e.TaskID,
				Project:       taskProject(e.TaskID),
				Summary:       fmt.Sprintf("boss gate retry %s at %.7s", e.TaskID, head),
				Decision:      fmt.Sprintf("boss retried gate for %s at %.7s", e.TaskID, head),
				Reason:        reason,
				Action:        fmt.Sprintf("accept, or `hivemill run stop %s`", e.TaskID),
				Reversible:    true,
				At:            at,
				NeedsReason:   true,
				AffectedTasks: 1,
				Evidence:      []ReviewEvidence{{Ref: "events.jsonl:ci_gate.boss_retry", Source: "events"}},
			}
			candidates = append(candidates, c)

		case "task.budget", autoExtendEvent:
			if by != BossName && by != autoByRunner {
				continue
			}
			if seenBudgetTask[e.TaskID] {
				continue
			}
			seenBudgetTask[e.TaskID] = true
			usd, _ := e.Data["usd"].(float64)
			oldUSD, _ := e.Data["task_budget_usd"].(float64)
			reason, _ := e.Data["reason"].(string)
			c := reviewCandidate{
				ID:                 fmt.Sprintf("budget-%s-%d", sanitizeID(e.TaskID), idx),
				Kind:               "budget",
				Subject:            e.TaskID,
				Project:            taskProject(e.TaskID),
				Summary:            fmt.Sprintf("%s set %s budget $%.2f", by, e.TaskID, usd),
				Decision:           fmt.Sprintf("%s set task budget for %s to $%.2f", by, e.TaskID, usd),
				Reason:             reason,
				Action:             fmt.Sprintf("accept, or `hivemill run stop %s`", e.TaskID),
				Reversible:         true,
				At:                 at,
				IsBudgetOrMoneyCfg: true,
				USDDelta:           math.Max(0, usd-oldUSD),
				NeedsReason:        true,
				UnpricedSpend:      unpricedByTask[e.TaskID],
				AffectedTasks:      1,
				Evidence:           []ReviewEvidence{{Ref: fmt.Sprintf("hm_task_budget:%s", e.TaskID), Source: "db"}},
				Links:              map[string]string{"db": "hm_task_budget:" + e.TaskID},
			}
			candidates = append(candidates, c)

		case "run.merged", "pr.merged":
			unattended, _ := e.Data["unattended"].(bool)
			if by != BossName && !unattended {
				continue
			}
			if seenMergeTask[e.TaskID] {
				continue
			}
			seenMergeTask[e.TaskID] = true
			reason, _ := e.Data["reason"].(string)
			run, hasRun := runsByTask[e.TaskID]
			t3Auto := unattended || (hasRun && run.Unattended)
			noRevert := !autoRevertOn && (!hasRun || (run.RevertedBy == "" && run.PRURL == ""))
			ev := []ReviewEvidence{{Ref: "events.jsonl:" + e.Event, Source: "events"}}
			if sid, ok := standingByTask[e.TaskID]; ok {
				ev = append(ev, ReviewEvidence{Ref: fmt.Sprintf("hm_standing_approvals:%d", sid), Source: "db"})
			}
			c := reviewCandidate{
				ID:                 fmt.Sprintf("merge-%s-%d", sanitizeID(e.TaskID), idx),
				Kind:               "merge",
				Subject:            e.TaskID,
				Project:            or(e.Project, taskProject(e.TaskID)),
				Summary:            fmt.Sprintf("merged %s", e.TaskID),
				Decision:           fmt.Sprintf("merged %s", e.TaskID),
				Reason:             reason,
				Action:             "accept, or revert merge commit if needed",
				Reversible:         autoRevertOn,
				At:                 at,
				T3AutoMerge:        t3Auto,
				IsBossMerge:        by == BossName,
				NonRevertibleMerge: autoRevertExplicitOff,
				NoRevertPath:       noRevert,
				UnpricedSpend:      unpricedByTask[e.TaskID],
				AffectedTasks:      1,
				Evidence:           ev,
			}
			if t3Auto {
				c.Summary = fmt.Sprintf("unattended T3 merge %s", e.TaskID)
				c.Decision = fmt.Sprintf("runner merged T3 task %s without owner", e.TaskID)
			}
			candidates = append(candidates, c)

		case "merge.note", "judge.unasked_ok":
			note, _ := e.Data["note"].(string)
			if note == "" {
				note, _ = e.Data["why"].(string)
			}
			c := reviewCandidate{
				ID:            fmt.Sprintf("note-%s-%d", sanitizeID(e.TaskID), idx),
				Kind:          "merge-note",
				Subject:       e.TaskID,
				Project:       or(e.Project, taskProject(e.TaskID)),
				Summary:       fmt.Sprintf("merged with note %s", e.TaskID),
				Decision:      fmt.Sprintf("merged %s with note: %s", e.TaskID, oneLine(note, 120)),
				Reason:        note,
				Action:        "accept, or open follow-up task",
				Reversible:    true,
				At:            at,
				IsMergeNote:   true,
				AffectedTasks: 1,
				Evidence:      []ReviewEvidence{{Ref: "events.jsonl:" + e.Event, Source: "events"}},
			}
			candidates = append(candidates, c)
		}
	}

	// SQLite queries (guarded against missing tables in minimal test DBs).
	if sqErr == nil && sq != nil && sq.db != nil {
		// events WHERE action='boss-decision'
		type evRow struct {
			id             int64
			ts, eid, detail string
		}
		var evRows []evRow
		if rows, err := sq.db.Query(`SELECT id, ts, entity_id, detail FROM events WHERE action='boss-decision' ORDER BY id DESC`); err == nil {
			for rows.Next() {
				var er evRow
				if rows.Scan(&er.id, &er.ts, &er.eid, &er.detail) == nil {
					evRows = append(evRows, er)
				}
			}
			rows.Close()
		}
		for _, er := range evRows {
			id, ts, eid, detail := er.id, er.ts, er.eid, er.detail
			key := tsKey(ts) + "|" + eid + "|"
			matched := false
			for k, ci := range seenBossKey {
				if strings.HasPrefix(k, key) {
					candidates[ci].Evidence = append(candidates[ci].Evidence, ReviewEvidence{Ref: fmt.Sprintf("events:%d", id), Source: "db"})
					if candidates[ci].Links == nil {
						candidates[ci].Links = map[string]string{}
					}
					candidates[ci].Links["db"] = fmt.Sprintf("events:%d", id)
					matched = true
					break
				}
			}
			if matched {
				continue
			}
			at, _ := time.Parse(time.RFC3339, ts)
			c := reviewCandidate{
				ID:            fmt.Sprintf("event-%d", id),
				Kind:          "boss-decision",
				Subject:       eid,
				Project:       taskProject(eid),
				Summary:       oneLine(detail, 100),
				Decision:      detail,
				Reason:        detail,
				Action:        "accept, or review in boss chat",
				Reversible:    true,
				At:            at,
				AffectedTasks: boolInt(strings.HasPrefix(eid, "T-")),
				Evidence:      []ReviewEvidence{{Ref: fmt.Sprintf("events:%d", id), Source: "db"}},
				Links:         map[string]string{"db": fmt.Sprintf("events:%d", id)},
			}
			if strings.Contains(strings.ToLower(detail), "budget") {
				c.IsBudgetOrMoneyCfg = true
			}
			candidates = append(candidates, c)
		}

		// hm_task_budget
		type budgetRow struct {
			task, words, by, rec string
			usd                  float64
		}
		var budgetRows []budgetRow
		if rows, err := sq.db.Query(`SELECT task, usd, owner_words, recorded_by, recorded FROM hm_task_budget WHERE recorded_by NOT IN ('owner', 'owner (via boss)')`); err == nil {
			for rows.Next() {
				var br budgetRow
				if rows.Scan(&br.task, &br.usd, &br.words, &br.by, &br.rec) == nil {
					budgetRows = append(budgetRows, br)
				}
			}
			rows.Close()
		}
		for _, br := range budgetRows {
			if seenBudgetTask[br.task] {
				continue
			}
			at, _ := time.Parse(time.RFC3339, br.rec)
			candidates = append(candidates, reviewCandidate{
				ID:                 "budget-" + sanitizeID(br.task),
				Kind:               "budget",
				Subject:            br.task,
				Project:            taskProject(br.task),
				Summary:            fmt.Sprintf("%s set %s budget $%.2f", br.by, br.task, br.usd),
				Decision:           fmt.Sprintf("%s set task budget for %s to $%.2f", br.by, br.task, br.usd),
				Reason:             br.words,
				Action:             fmt.Sprintf("accept, or `hivemill run stop %s`", br.task),
				Reversible:         true,
				At:                 at,
				IsBudgetOrMoneyCfg: true,
				USDDelta:           br.usd,
				NeedsReason:        true,
				UnpricedSpend:      unpricedByTask[br.task],
				AffectedTasks:      1,
				Evidence:           []ReviewEvidence{{Ref: "hm_task_budget:" + br.task, Source: "db"}},
				Links:              map[string]string{"db": "hm_task_budget:" + br.task},
			})
		}

		// verdicts (collapse duplicates per task_id + head_sha + verdict)
		type verdictRow struct {
			id                                         int64
			task, verdict, head, summary, author, created string
		}
		var verdictRows []verdictRow
		if rows, err := sq.db.Query(`SELECT id, task_id, verdict, head_sha, summary, author, created FROM verdicts WHERE author NOT IN ('owner', 'owner (via boss)', 'hivemill') ORDER BY id DESC`); err == nil {
			for rows.Next() {
				var vr verdictRow
				if rows.Scan(&vr.id, &vr.task, &vr.verdict, &vr.head, &vr.summary, &vr.author, &vr.created) == nil {
					verdictRows = append(verdictRows, vr)
				}
			}
			rows.Close()
		}
		seenVerdict := map[string]bool{}
		for _, vr := range verdictRows {
			id, task, verdict, head, summary, author, created := vr.id, vr.task, vr.verdict, vr.head, vr.summary, vr.author, vr.created
			vkey := task + "|" + head + "|" + verdict
			if seenVerdict[vkey] {
				continue
			}
			seenVerdict[vkey] = true
			at, _ := time.Parse(time.RFC3339, created)
			run := runsByTask[task]
			riskyOrT3 := run.Risky || strings.EqualFold(run.Tier, "T3")
			isMerge := strings.EqualFold(verdict, "pass") || strings.EqualFold(verdict, "MERGE")
			lowSum := strings.ToLower(summary)
			invalid := strings.Contains(lowSum, "no valid verdict") || strings.Contains(lowSum, "invalid")
			c := reviewCandidate{
				ID:                  fmt.Sprintf("verdict-%d", id),
				Kind:                "verdict",
				Subject:             task,
				Project:             or(run.Project, taskProject(task)),
				Summary:             fmt.Sprintf("%s verdict %s on %s", author, verdict, task),
				Decision:            fmt.Sprintf("%s answered %s for %s (%.7s)", author, verdict, task, head),
				Reason:              oneLine(summary, 200),
				Action:              fmt.Sprintf("accept, or inspect `hivemill task show %s`", task),
				Reversible:          true,
				At:                  at,
				IsJudgeMerge:        isMerge,
				RiskyOrT3:           riskyOrT3,
				JudgeVerdictInvalid: invalid,
				AffectedTasks:       1,
				Evidence:            []ReviewEvidence{{Ref: fmt.Sprintf("verdicts:%d", id), Source: "db"}},
				Links:               map[string]string{"db": fmt.Sprintf("verdicts:%d", id)},
			}
			candidates = append(candidates, c)
		}

		// hm_asks (open owner-targeted asks with model-proposed action)
		if rows, err := sq.db.Query(`SELECT id, project, task, question, asked_by, asked, action FROM hm_asks WHERE status='open' AND to_role='owner' AND asked_by!='owner' AND action!=''`); err == nil {
			defer rows.Close()
			for rows.Next() {
				var id int64
				var proj, task, question, askedBy, asked, action string
				if rows.Scan(&id, &proj, &task, &question, &askedBy, &asked, &action) != nil {
					continue
				}
				at, _ := time.Parse(time.RFC3339, asked)
				subj := or(task, or(proj, fmt.Sprintf("#%d", id)))
				candidates = append(candidates, reviewCandidate{
					ID:                 fmt.Sprintf("ask-%d", id),
					Kind:               "ask",
					Subject:            subj,
					Project:            proj,
					Summary:            fmt.Sprintf("ask #%d (%s): %s", id, askedBy, oneLine(question, 80)),
					Decision:           fmt.Sprintf("%s proposed `%s`: %s", askedBy, action, oneLine(question, 120)),
					Reason:             oneLine(question, 200),
					Action:             fmt.Sprintf("answer: `hivemill ask answer %d --owner-words '...' '...'`", id),
					Reversible:         true,
					At:                 at,
					IsOwnerProposalAsk: true,
					AffectedTasks:      boolInt(task != ""),
					Evidence:           []ReviewEvidence{{Ref: fmt.Sprintf("hm_asks:%d", id), Source: "db"}},
					Links:              map[string]string{"db": fmt.Sprintf("hm_asks:%d", id)},
				})
			}
		}
	}

	// Standalone haft decisions.
	for decID, f := range hw.ByDecision {
		at, _ := time.Parse(time.RFC3339, f.DerivedAt)
		ev := append([]ReviewEvidence{{Ref: decID, Source: "haft", Detail: f.Status}}, f.EvidenceDetails...)
		c := reviewCandidate{
			ID:            "haft-" + sanitizeID(decID),
			Kind:          "haft",
			Subject:       or(f.SubjectRef, decID),
			Project:       taskProject(f.SubjectRef),
			Summary:       fmt.Sprintf("haft %s (%s)", decID, or(f.Title, f.Status)),
			Decision:      or(f.Title, decID),
			Reason:        f.ChoiceReason,
			Action:        fmt.Sprintf("accept, or run `haft change case %s --json`", decID),
			Reversible:    true,
			At:            at,
			AffectedFiles: f.AffectedFiles,
			AffectedTasks: boolInt(strings.HasPrefix(f.SubjectRef, "T-")),
			Evidence:      ev,
			Links:         map[string]string{"haft_case": "haft change case " + decID + " --json"},
		}
		candidates = append(candidates, c)
	}

	return candidates, lastOwnerSaid, reviewed
}

func classifyBossCommand(c *reviewCandidate, cmd string, data map[string]any, autoRevertOn, autoRevertExplicitOff bool) {
	low := strings.ToLower(cmd)
	switch {
	case strings.Contains(low, "guard") || strings.Contains(low, "deny") || strings.Contains(low, "workflow") ||
		strings.Contains(low, "release") || strings.Contains(low, "t3_auto_merge") ||
		strings.Contains(low, "max_seven_day_pct") || strings.Contains(low, "max_five_hour_pct") ||
		strings.Contains(low, "project gate") || strings.Contains(low, "project review") ||
		strings.Contains(low, "resume") || strings.Contains(low, "goal approve") ||
		strings.Contains(low, "alert_cmd") || strings.Contains(low, "token") || strings.Contains(low, "secret"):
		c.OwnerBoundary = true
		if strings.Contains(low, "guard") || strings.Contains(low, "deny") {
			c.ChangedProtectionOrGuardTest = true
		}
	case cmd == "task budget" || cmd == "config task_budget_usd":
		c.IsBudgetOrMoneyCfg = true
		oldV := floatData(data, "old")
		newV := floatData(data, "new")
		if newV == 0 {
			newV = floatData(data, "usd")
		}
		c.USDDelta = math.Max(0, newV-oldV)
		if cmd == "config task_budget_usd" {
			c.Action = fmt.Sprintf("accept, or `hivemill config task_budget_usd %.0f --owner-words '...'`", oldV)
		} else if c.Subject != "" {
			c.Action = fmt.Sprintf("accept, or `hivemill run stop %s`", c.Subject)
		}
	case cmd == "merge":
		c.IsBossMerge = true
		pr, _ := data["pr"].(string)
		c.NoRevertPath = !autoRevertOn && pr == ""
		c.NonRevertibleMerge = autoRevertExplicitOff
		c.Reversible = autoRevertOn
	case cmd == "task update --reserve" || cmd == "task update --unreserve" || cmd == "task update --acceptance" || cmd == "project checks" || cmd == "gate retry" || cmd == "task retry":
		// T4 routine
	}
}

func strData(m map[string]any, k string) string {
	s, _ := m[k].(string)
	return s
}

func floatData(m map[string]any, k string) float64 {
	switch v := m[k].(type) {
	case float64:
		return v
	case int:
		return float64(v)
	case string:
		f, _ := strconv.ParseFloat(strings.TrimSpace(v), 64)
		return f
	}
	return 0
}

func tsKey(ts string) string {
	if len(ts) >= 16 {
		return ts[:16]
	}
	return ts
}

func sanitizeID(s string) string {
	return strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			return r
		}
		return '-'
	}, s)
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func tierRank(tier string) int {
	switch tier {
	case "T0":
		return 0
	case "T1":
		return 1
	case "T2":
		return 2
	case "T3":
		return 3
	default:
		return 4
	}
}

// scoreItem deterministically assigns a tier (T0..T4), integer score (0-100), and explainable scoring terms.
func scoreItem(c reviewCandidate, hf haftDecisionFacts, now, lastOwnerSaid time.Time) (tier, tierName string, score int, why []ReviewWhy) {
	why = []ReviewWhy{}
	switch {
	case c.OwnerBoundary || (c.Kind == "haft" && (hf.OperatorRequired || hf.MissingExplicitSubject)):
		tier, tierName = "T0", "owner-boundary"
	case c.IsBudgetOrMoneyCfg || c.T3AutoMerge || c.NonRevertibleMerge:
		tier, tierName = "T1", "money"
	case (c.IsJudgeMerge && c.RiskyOrT3) || c.IsBossMerge || c.IsMergeNote || c.IsOwnerProposalAsk:
		tier, tierName = "T2", "risky-merge"
	case (hf.HasCongruence && hf.MinCongruence < 2) || hf.Status == "refresh_due" || hf.RefreshDueClaims > 0 ||
		hf.DriftCount > 0 || hf.Expired || hf.NonSupporting || hf.InStale || hf.InDrifted || hf.InUnassessed || c.HaftDegradedDiagnostic:
		tier, tierName = "T3", "evidence-debt"
	default:
		tier, tierName = "T4", "routine"
	}

	add := func(term string, pts int) {
		if pts <= 0 {
			return
		}
		why = append(why, ReviewWhy{Term: term, Points: pts})
		score += pts
	}

	if tier == "T0" {
		pts := 60
		if c.ChangedProtectionOrGuardTest {
			pts += 20
		}
		add("ownerBoundary", pts)
	}

	moneyPts := min(20, int(math.Round(math.Abs(c.USDDelta))))
	if c.UnpricedSpend || (c.IsBudgetOrMoneyCfg && strings.TrimSpace(c.Reason) == "") {
		moneyPts += 10
	}
	add("money", moneyPts)

	fileSet := map[string]bool{}
	for _, f := range c.AffectedFiles {
		if f != "" {
			fileSet[f] = true
		}
	}
	for _, f := range hf.AffectedFiles {
		if f != "" {
			fileSet[f] = true
		}
	}
	blastPts := min(10, 2*len(fileSet)) + min(15, 5*c.AffectedTasks)
	add("blast", blastPts)

	if c.NoRevertPath {
		add("irreversibility", 15)
	}

	evidPts := 0
	if hf.HasCongruence && hf.MinCongruence < 2 {
		evidPts += 10
	}
	if hf.Expired {
		evidPts += 10
	}
	if hf.InStale || hf.InDrifted || hf.InUnassessed {
		evidPts += 10
	}
	add("evidence", evidPts)

	driftPts := 0
	if hf.DriftCount > 0 {
		driftPts += 10
	}
	if hf.ScopeRepairHint != "" {
		driftPts += 10
	}
	add("drift", driftPts)

	if hf.HasConflict || hf.HasOverlap {
		add("conflict", 15)
	}

	if !c.At.IsZero() && !now.IsZero() {
		since := c.At
		if !lastOwnerSaid.IsZero() && c.At.After(lastOwnerSaid) {
			since = lastOwnerSaid
		}
		days := max(0, int(now.Sub(since)/(24*time.Hour)))
		add("age", min(10, days))
	}

	if (c.NeedsReason && utf8.RuneCountInString(strings.TrimSpace(c.Reason)) < 12) || c.JudgeVerdictInvalid {
		add("confidenceGap", 10)
	}

	if score > 100 {
		score = 100
	}
	return tier, tierName, score, why
}

// Review returns the ranked, read-only decision-review queue.
func (r *Runner) Review(opts ReviewOpts) (Review, error) {
	now := opts.Now
	if now.IsZero() {
		now = time.Now()
	}
	rev := Review{
		GeneratedAt: now.UTC().Format(time.RFC3339),
		Items:       []ReviewItem{},
	}
	hw := gatherHaft(r, opts, now)
	if hw.Unread {
		rev.Haft = "unread"
	} else if hw.Configured {
		rev.Haft = "ok"
	}

	candidates, lastOwnerSaid, reviewed := r.gatherCandidates(hw)
	if hw.Unread && len(candidates) == 0 && opts.From.IsZero() {
		candidates = append(candidates, reviewCandidate{
			ID:                     "haft-unread",
			Kind:                   "haft",
			Subject:                "haft",
			Summary:                "haft governance data unread",
			Decision:               "haft could not be read from " + or(opts.HaftDir, r.Env.Home),
			Action:                 "run `haft check --json` from the factory home",
			Reversible:             true,
			HaftDegradedDiagnostic: true,
			Evidence:               []ReviewEvidence{{Ref: "haft: unread", Source: "haft"}},
		})
	}

	for _, c := range candidates {
		if opts.Project != "" && c.Project != opts.Project && c.Subject != opts.Project {
			continue
		}
		if !opts.From.IsZero() && (c.At.IsZero() || c.At.Before(opts.From)) {
			continue
		}
		if !opts.To.IsZero() && (c.At.IsZero() || !c.At.Before(opts.To)) {
			continue
		}

		var hf haftDecisionFacts
		if c.Kind == "haft" {
			decID := strings.TrimPrefix(c.ID, "haft-")
			if f, ok := hw.ByDecision[decID]; ok {
				hf = f
			}
		} else if list := hw.BySubject[c.Subject]; len(list) > 0 {
			hf = list[0]
		}

		tier, tierName, score, why := scoreItem(c, hf, now, lastOwnerSaid)
		ev := slices.Clone(c.Evidence)
		if ev == nil {
			ev = []ReviewEvidence{}
		}
		if c.Kind != "haft" && hf.DecisionID != "" {
			ev = append(ev, ReviewEvidence{Ref: hf.DecisionID, Source: "haft", Detail: hf.Status})
			ev = append(ev, hf.EvidenceDetails...)
		}
		if hw.Unread {
			hasUnread := false
			for _, e := range ev {
				if e.Ref == "haft: unread" {
					hasUnread = true
					break
				}
			}
			if !hasUnread {
				ev = append(ev, ReviewEvidence{Ref: "haft: unread", Source: "haft"})
			}
		}

		revAt := reviewed[c.ID]
		isReviewed := false
		if revAt != "" {
			if rt, err := time.Parse(time.RFC3339, revAt); err == nil && (c.At.IsZero() || !c.At.After(rt)) {
				isReviewed = true
			}
		}
		if isReviewed && !opts.All {
			continue
		}

		atStr := ""
		if !c.At.IsZero() {
			atStr = c.At.UTC().Format(time.RFC3339)
		}
		rev.Items = append(rev.Items, ReviewItem{
			ID:         c.ID,
			Tier:       tier,
			TierName:   tierName,
			Score:      score,
			Kind:       c.Kind,
			Subject:    c.Subject,
			Project:    c.Project,
			Summary:    c.Summary,
			At:         atStr,
			Why:        why,
			Decision:   c.Decision,
			Reason:     c.Reason,
			Evidence:   ev,
			Action:     c.Action,
			Reversible: c.Reversible,
			Reviewed:   isReviewed,
			ReviewedAt: revAt,
			Links:      c.Links,
			atTime:     c.At,
		})
	}

	sort.Slice(rev.Items, func(i, j int) bool {
		a, b := rev.Items[i], rev.Items[j]
		if ta, tb := tierRank(a.Tier), tierRank(b.Tier); ta != tb {
			return ta < tb
		}
		if a.Score != b.Score {
			return a.Score > b.Score
		}
		if !a.atTime.Equal(b.atTime) {
			if a.atTime.IsZero() {
				return false
			}
			if b.atTime.IsZero() {
				return true
			}
			return a.atTime.Before(b.atTime) // older first
		}
		return a.ID < b.ID
	})

	if opts.Limit > 0 && len(rev.Items) > opts.Limit {
		rev.Items = rev.Items[:opts.Limit]
	}
	return rev, nil
}

// Line formats one ReviewItem as a single line for Digest and Brief.
func (item ReviewItem) Line() string {
	at := "-"
	if !item.atTime.IsZero() {
		at = item.atTime.Format("2006-01-02 15:04")
	} else if item.At != "" {
		at = item.At
	}
	rev := "no"
	if item.Reversible {
		rev = "yes"
	}
	return fmt.Sprintf("[%s %s] score %d: %s (%s) why: %s, reversible: %s — action: %s",
		item.Tier, item.TierName, item.Score, item.Summary, at, item.whyText(), rev, item.Action)
}

// Block formats one ReviewItem as a 4-line CLI block.
func (item ReviewItem) Block(idx int) string {
	at := "-"
	if !item.atTime.IsZero() {
		at = item.atTime.Format("2006-01-02 15:04")
	} else if item.At != "" {
		at = item.At
	}
	rev := "no"
	if item.Reversible {
		rev = "yes"
	}
	var evParts []string
	for _, e := range item.Evidence {
		if e.Detail != "" {
			evParts = append(evParts, fmt.Sprintf("%s (%s)", e.Ref, e.Detail))
		} else {
			evParts = append(evParts, e.Ref)
		}
	}
	if len(evParts) == 0 {
		evParts = append(evParts, "none")
	}
	dec := item.Decision
	if item.Reason != "" {
		dec += ": " + item.Reason
	}
	return fmt.Sprintf("%d. [%s %s] %s (%s) why: %s, reversible: %s\n   decision: %s\n   evidence: %s.\n   action: %s",
		idx, item.Tier, item.TierName, item.Summary, at, item.whyText(), rev, dec, strings.Join(evParts, "; "), item.Action)
}

func (item ReviewItem) whyText() string {
	if len(item.Why) == 0 {
		return "none"
	}
	parts := make([]string, 0, len(item.Why))
	for _, w := range item.Why {
		parts = append(parts, fmt.Sprintf("%s %d", w.Term, w.Points))
	}
	return strings.Join(parts, ", ")
}

// ReviewAck marks a decision-review item as reviewed so it is hidden from the default queue.
func (r *Runner) ReviewAck(id, note string, now time.Time) (ReviewItem, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return ReviewItem{}, fmt.Errorf("%w: review ack needs an item id", ErrRefused)
	}
	if now.IsZero() {
		now = time.Now()
	}
	rev, err := r.Review(ReviewOpts{All: true, Now: now})
	if err != nil {
		return ReviewItem{}, err
	}
	var target *ReviewItem
	for i := range rev.Items {
		if rev.Items[i].ID == id {
			target = &rev.Items[i]
			break
		}
	}
	if target == nil {
		return ReviewItem{}, fmt.Errorf("unknown review item %q", id)
	}

	actor := or(r.Env.Actor, "owner")
	isOwner := (actor == "owner" || r.Env.Actor == "") && !r.Env.AgentSession
	if !isOwner {
		if !r.IsBoss() {
			return ReviewItem{}, fmt.Errorf("%w: only the owner or boss may acknowledge review items", ErrRefused)
		}
		if target.Tier != "T4" && r.OwnerWords == "" {
			return ReviewItem{}, fmt.Errorf("%w: %s is %s: only T4 routine items may be marked reviewed by the boss without --owner-words", ErrRefused, target.ID, target.Tier)
		}
	}

	sq, err := r.sq()
	if err != nil {
		return ReviewItem{}, err
	}
	ts := now.UTC().Format(time.RFC3339)
	note = strings.TrimSpace(ScrubSecrets(note))
	if _, err := sq.db.Exec(`INSERT OR REPLACE INTO hm_decision_reviews(id, actor, note, reviewed) VALUES(?, ?, ?, ?)`, id, actor, note, ts); err != nil {
		return ReviewItem{}, err
	}
	_ = r.Store.Event(actor, "review", id, "review-acked", note)
	_ = r.Log.Emit("review.acked", nil, Event{Role: actor, Data: map[string]any{"id": id, "tier": target.Tier, "note": note}})
	target.Reviewed = true
	target.ReviewedAt = ts
	return *target, nil
}
