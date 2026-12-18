package hm

import (
	"net/http"
	"strconv"
)

// ObsReviewPage is the model for /review (signed-in decision review queue).
type ObsReviewPage struct {
	Signed      bool
	Haft        string
	GeneratedAt string
	Total       int
	All         bool
	Items       []ReviewItem
}

func (s *obsServer) reviewPage(req *http.Request, p *obsPage) any {
	signed := validSession(s.consoleDir(), sessionOf(req), s.now())
	q := req.URL.Query()
	all := q.Get("all") == "1"
	limit := 50
	if n, err := strconv.Atoi(q.Get("limit")); err == nil && n > 0 && n <= 200 {
		limit = n
	}
	rev, _ := s.r.Review(ReviewOpts{
		Project: p.PFilter,
		Limit:   limit,
		All:     all,
		Now:     s.now(),
	})
	if req.URL.Path == "/api/obs/review" {
		return rev
	}
	p.Kind, p.Section, p.Title = "review", "review", "Review"
	p.Crumbs = append(p.Crumbs, crumb{"review", ""})
	p.ReviewPg = &ObsReviewPage{
		Signed:      signed,
		Haft:        rev.Haft,
		GeneratedAt: rev.GeneratedAt,
		Total:       len(rev.Items),
		All:         all,
		Items:       rev.Items,
	}
	return nil
}
