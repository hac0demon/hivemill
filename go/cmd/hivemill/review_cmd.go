package main

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"

	"factory/go/internal/hm"
)

func cmdReview(r *hm.Runner, args []string, stdout, stderr io.Writer) int {
	if len(args) > 0 && args[0] == "ack" {
		var id, note string
		for i := 1; i < len(args); i++ {
			a := args[i]
			switch {
			case a == "--note":
				if i+1 >= len(args) {
					fmt.Fprintln(stderr, "usage: hivemill review ack ID [--note TEXT]")
					return 2
				}
				note = args[i+1]
				i++
			case strings.HasPrefix(a, "--note="):
				note = strings.TrimPrefix(a, "--note=")
			case strings.HasPrefix(a, "-"):
				fmt.Fprintln(stderr, "usage: hivemill review ack ID [--note TEXT]")
				return 2
			case id == "":
				id = a
			default:
				fmt.Fprintln(stderr, "usage: hivemill review ack ID [--note TEXT]")
				return 2
			}
		}
		if id == "" {
			fmt.Fprintln(stderr, "usage: hivemill review ack ID [--note TEXT]")
			return 2
		}
		item, err := r.ReviewAck(id, note, time.Now())
		if err != nil {
			return fail(stderr, err)
		}
		fmt.Fprintf(stdout, "reviewed %s (%s)\n", item.ID, item.Tier)
		return 0
	}

	fs := newFlags("review", stderr)
	project := fs.String("project", "", "filter by project")
	limit := fs.Int("limit", 10, "maximum items to show")
	all := fs.Bool("all", false, "include reviewed items")
	asJSON := fs.Bool("json", false, "output JSON")
	haftDir := fs.String("haft", "", "haft directory")
	if fs.Parse(args) != nil || fs.NArg() != 0 {
		fmt.Fprintln(stderr, "usage: hivemill review [--project P] [--limit N] [--all] [--json] [--haft DIR]")
		return 2
	}

	rev, err := r.Review(hm.ReviewOpts{
		Project: *project,
		Limit:   *limit,
		All:     *all,
		HaftDir: *haftDir,
		Now:     time.Now(),
	})
	if err != nil {
		return fail(stderr, err)
	}
	if *asJSON {
		b, err := json.MarshalIndent(rev, "", "  ")
		if err != nil {
			return fail(stderr, err)
		}
		fmt.Fprintf(stdout, "%s\n", b)
		return 0
	}
	if len(rev.Items) == 0 {
		fmt.Fprintln(stdout, "no decisions to review")
		return 0
	}
	for i, item := range rev.Items {
		if i > 0 {
			fmt.Fprintln(stdout)
		}
		fmt.Fprintln(stdout, strings.TrimRight(item.Block(i+1), "\n"))
	}
	return 0
}
