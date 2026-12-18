package main

import (
	"fmt"
	"io"
	"strings"

	"factory/go/internal/hm"
)

// cmdModel is the model registry (docs/design/model-registry.md): one hm_models row per (project, name) says the
// runtime a name runs on, its kind (endpoint or cli), the id that runtime resolves, the endpoint and key env, and the
// prices. Resolution refuses a name the registry does not know and a row whose runtime is not the role's runtime, so a
// model a runtime cannot run (T-0001: claude-opus-5-5 on omp) is caught before a session starts.
func cmdModel(r *hm.Runner, args []string, stdout, stderr io.Writer) int {
	usage := "usage: hivemill model list [--project P] | model set NAME [--project P] [--runtime RT] [--kind endpoint|cli] " +
		"[--model-id ID] [--base-url URL] [--api-key-env VAR] [--effort E] [--roles task,judge,...] [--price-in USD] " +
		"[--price-out USD] [--price-cache-read USD] [--price-cache-write USD] [--notes TEXT] | model remove NAME [--project P]"
	s := sqliteOf(r, stderr)
	if s == nil {
		return 1
	}
	switch {
	case len(args) >= 1 && args[0] == "list":
		fs := newFlags("model list", stderr)
		project := fs.String("project", "", "project id (empty: the default rows every project falls back to)")
		if fs.Parse(args[1:]) != nil || fs.NArg() > 0 {
			fmt.Fprintln(stderr, usage)
			return 2
		}
		ms, err := s.Models(*project)
		if err != nil {
			return fail(stderr, err)
		}
		if len(ms) == 0 {
			fmt.Fprintf(stdout, "no model rows for project %q\n", *project)
			return 0
		}
		for _, m := range ms {
			price := "unpriced"
			if m.PriceInMtok != nil || m.PriceOutMtok != nil {
				price = fmt.Sprintf("in %s out %s USD per Mtok", priceOf(m.PriceInMtok), priceOf(m.PriceOutMtok))
			}
			base := ""
			if m.Kind == hm.ModelKindEndpoint && m.BaseURL != "" {
				base = " base " + m.BaseURL
			}
			fmt.Fprintf(stdout, "%s %s runtime %s kind %s id %s%s %s\n", orDefault(m.Project), m.Name, m.Runtime, m.Kind, m.ModelID, base, price)
		}
		return 0
	case len(args) >= 2 && args[0] == "set":
		fs := newFlags("model set", stderr)
		project := fs.String("project", "", "project id (empty: a default row)")
		runtime := fs.String("runtime", hm.RuntimeClaude, "claude | pi | omp | agy | codex")
		kind := fs.String("kind", "", "endpoint | cli (default from the runtime)")
		modelID := fs.String("model-id", "", "the id the runtime resolves (default the name, without local/)")
		base := fs.String("base-url", "", "endpoint: the OpenAI-compatible base URL (default local_base_url)")
		keyEnv := fs.String("api-key-env", "", "endpoint: the env var holding the key (empty = none)")
		effort := fs.String("effort", "", "low | medium | high | xhigh | max (empty = the role's effort)")
		roles := fs.String("roles", "", "the roles that may pick it (empty = all)")
		priceIn := fs.Float64("price-in", -1, "USD per 1M input tokens (-1 = unknown)")
		priceOut := fs.Float64("price-out", -1, "USD per 1M output tokens (-1 = unknown)")
		priceRead := fs.Float64("price-cache-read", -1, "USD per 1M cache-read tokens (-1 = unknown)")
		priceWrite := fs.Float64("price-cache-write", -1, "USD per 1M cache-write tokens (-1 = unknown)")
		notes := fs.String("notes", "", "a note for the owner")
		if fs.Parse(args[2:]) != nil || fs.NArg() > 0 {
			fmt.Fprintln(stderr, usage)
			return 2
		}
		m := hm.ModelRow{Project: *project, Name: args[1], Runtime: *runtime, Kind: *kind, ModelID: *modelID,
			BaseURL: *base, APIKeyEnv: *keyEnv, Effort: *effort, Roles: *roles, Notes: *notes,
			PriceInMtok: priceArg(*priceIn), PriceOutMtok: priceArg(*priceOut),
			PriceCacheReadMtok: priceArg(*priceRead), PriceCacheWriteMtok: priceArg(*priceWrite)}
		if m.Kind == "" {
			m.Kind = hm.ModelKindOf(m.Runtime)
		}
		if m.ModelID == "" {
			m.ModelID = strings.TrimPrefix(m.Name, "local/")
		}
		if m.Kind == hm.ModelKindEndpoint && m.BaseURL == "" {
			m.BaseURL = strings.TrimSpace(r.Store.Cfg("local_base_url"))
		}
		if err := s.PutModelRow(m); err != nil {
			return fail(stderr, err)
		}
		fmt.Fprintf(stdout, "model %s: %s on %s (%s, id %s)\n", orDefault(m.Project), m.Name, m.Runtime, m.Kind, m.ModelID)
		return 0
	case len(args) >= 2 && args[0] == "remove":
		fs := newFlags("model remove", stderr)
		project := fs.String("project", "", "project id (empty: a default row)")
		if fs.Parse(args[2:]) != nil || fs.NArg() > 0 {
			fmt.Fprintln(stderr, usage)
			return 2
		}
		removed, err := s.RemoveModelRow(*project, args[1])
		if err != nil {
			return fail(stderr, err)
		}
		if !removed {
			return fail(stderr, fmt.Errorf("no model row %q for project %q", args[1], *project))
		}
		fmt.Fprintf(stdout, "model %s: %s removed\n", orDefault(*project), args[1])
		return 0
	}
	fmt.Fprintln(stderr, usage)
	return 2
}

func orDefault(s string) string {
	if s == "" {
		return "default"
	}
	return s
}

// priceArg is a --price-* flag: -1 (the default) is unknown, a nil price, so the row stays unpriced; 0 is free.
func priceArg(v float64) *float64 {
	if v < 0 {
		return nil
	}
	x := v
	return &x
}

func priceOf(p *float64) string {
	switch {
	case p == nil:
		return "unknown"
	case *p == 0:
		return "free"
	}
	return fmt.Sprintf("%g", *p)
}
