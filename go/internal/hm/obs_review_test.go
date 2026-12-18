package hm

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestDigestAndBriefIncludeReviewQueue(t *testing.T) {
	r, _, _ := bossRunner(t)
	now := time.Now()
	day := time.Date(now.Year(), now.Month(), now.Day(), 12, 0, 0, 0, now.Location())
	writeBossEvent(t, r, day.Add(-2*time.Hour), "boss.decision", "T-0501", map[string]any{
		"command": "task budget", "by": BossName, "old": 5.0, "new": 18.0, "reason": "zz-test needs 25-minute judge",
	})

	d, err := r.BuildDigest(day)
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Review) == 0 {
		t.Fatalf("expected at least 1 review item in digest")
	}
	md := d.Markdown(day)
	idxRev := strings.Index(md, "## Decisions to review (")
	idxBoss := strings.Index(md, "## Boss decisions (")
	if idxRev < 0 || idxBoss < 0 || idxRev > idxBoss {
		t.Fatalf("digest section order wrong (rev=%d, boss=%d):\n%s", idxRev, idxBoss, md)
	}

	writeBossEvent(t, r, now.Add(-2*time.Hour), "boss.decision", "T-0502", map[string]any{
		"command": "task budget", "by": BossName, "old": 5.0, "new": 18.0, "reason": "zz-test needs 25-minute judge",
	})
	brief := strings.Join(r.Brief(now), "\n")
	if !strings.Contains(brief, "review: [T1 money] score ") {
		t.Fatalf("brief missing top review line:\n%s", brief)
	}
}

func TestObsReviewPageAndAPI(t *testing.T) {
	c := newConsoleRig(t)
	writeBossEvent(t, c.r, time.Now().Add(-time.Hour), "boss.decision", "T-0601", map[string]any{
		"command": "task budget", "by": BossName, "old": 5.0, "new": 15.0, "reason": "zz-test obs review",
	})

	// Signed-out /review returns 200 and hides table behind sign-in prompt.
	w := c.do("GET", "/review", nil, "", nil)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "hivemill console login") || strings.Contains(w.Body.String(), "T-0601") {
		t.Fatalf("signed-out /review: code=%d body=%.300s", w.Code, w.Body.String())
	}

	// Signed-in /review renders table without <script or style=.
	sess := c.login()
	w = c.do("GET", "/review", nil, sess, nil)
	body := w.Body.String()
	if w.Code != http.StatusOK || !strings.Contains(body, "T-0601") {
		t.Fatalf("signed-in /review: code=%d body=%.300s", w.Code, body)
	}
	if strings.Contains(strings.ToLower(body), "<script") || strings.Contains(body, " style=") {
		t.Fatalf("/review must not contain script or style attributes")
	}

	// /api/obs/review returns valid Review JSON.
	w = c.do("GET", "/api/obs/review", nil, "", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("/api/obs/review: code=%d", w.Code)
	}
	var rev Review
	if err := json.Unmarshal(w.Body.Bytes(), &rev); err != nil || len(rev.Items) == 0 {
		t.Fatalf("/api/obs/review invalid: err=%v items=%d", err, len(rev.Items))
	}
}
