package hm

import (
	"fmt"
	"strings"
)

// The model registry (docs/design/model-registry.md): hm_models holds one row per (project, name). A row says the
// runtime the name runs on, its kind (endpoint: an OpenAI-compatible base URL; cli: the runtime's own binary), the id
// that runtime resolves, the endpoint and its key env, and the prices. project "" is the default row every project
// falls back to. Resolution refuses a name the registry does not know, and a row whose runtime is not the runtime the
// role runs on, so a judge that cannot run its model (T-0001: claude-opus-5-5 on omp) is caught before it starts.

// ModelKinds are the kinds a registry row may name.
const (
	ModelKindEndpoint = "endpoint"
	ModelKindCLI      = "cli"
)

// ModelRow is one registry row; a nil price is unknown (unpriced), 0 is free.
type ModelRow struct {
	Project, Name, Runtime, Kind, ModelID, BaseURL, APIKeyEnv, Effort, Roles, Notes string
	PriceInMtok, PriceOutMtok, PriceCacheReadMtok, PriceCacheWriteMtok              *float64
}

// ResolvedModel is a registry row as a session or judge runs it.
type ResolvedModel struct {
	Name, Runtime, Kind, ModelID, Effort, BaseURL, APIKeyEnv string
}

// ResolveModel looks up (project, name), then the default row, and refuses both misses. An endpoint without a base
// URL takes the configured local_base_url (today's local endpoint); a cli row runs the runtime's own binary.
func (r *Runner) ResolveModel(project, name string) (*ResolvedModel, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, fmt.Errorf("model: empty name")
	}
	row, ok, err := r.Store.ModelRow(project, name)
	if err != nil {
		return nil, err
	}
	if !ok && project != "" {
		if row, ok, err = r.Store.ModelRow("", name); err != nil {
			return nil, err
		}
	}
	if !ok { // not registered: today's behaviour, so an old config keeps working; only a registered row gates the runtime
		res := &ResolvedModel{Name: name, Kind: ModelKindCLI, ModelID: strings.TrimPrefix(name, "local/")}
		base := strings.TrimSpace(r.Store.Cfg("local_base_url"))
		if strings.HasPrefix(name, "local/") || strings.HasPrefix(name, "ollama/") ||
			(base != "" && !strings.HasPrefix(name, "claude-") && !strings.HasPrefix(name, "gemini-")) {
			res.Kind, res.BaseURL = ModelKindEndpoint, base
		}
		return res, nil
	}
	res := &ResolvedModel{Name: name, Runtime: row.Runtime, Kind: or(row.Kind, ModelKindEndpoint), ModelID: or(row.ModelID, name), Effort: row.Effort}
	if res.Kind == ModelKindEndpoint {
		res.BaseURL, res.APIKeyEnv = row.BaseURL, row.APIKeyEnv
		if res.BaseURL == "" {
			res.BaseURL = strings.TrimSpace(r.Store.Cfg("local_base_url"))
		}
	}
	return res, nil
}

// ModelRuntimeAgreement refuses name for runtime rt when the registry says another runtime: one name meaning different
// things per runtime is why a judge started with a model its runtime could not run.
func (r *Runner) ModelRuntimeAgreement(project, name, rt string) error {
	row, ok, err := r.Store.ModelRow(project, name)
	if err != nil {
		return err
	}
	if !ok && project != "" {
		if row, ok, err = r.Store.ModelRow("", name); err != nil {
			return err
		}
	}
	if !ok || strings.TrimSpace(row.Runtime) == "" || row.Runtime == rt {
		return nil
	}
	return fmt.Errorf("model %q is registered on runtime %s, not %s (change the runtime, or register %q on %s)", name, row.Runtime, rt, name, rt)
}

// ModelKindOf is the kind a runtime's model runs as: the claude, agy and codex binaries are the CLI; pi and omp reach
// an OpenAI-compatible endpoint (the local server).
func ModelKindOf(rt string) string {
	switch rt {
	case RuntimePi, RuntimeOmp:
		return ModelKindEndpoint
	default:
		return ModelKindCLI
	}
}

// CheckModelRow refuses a row that resolution would not know: a name, a runtime, and a kind of endpoint or cli, with a
// model id for a cli and an http(s) base URL for an endpoint.
func CheckModelRow(m ModelRow) error {
	if strings.TrimSpace(m.Name) == "" {
		return fmt.Errorf("model row: empty name")
	}
	if strings.ContainsAny(m.Name, " \t\r\n") {
		return fmt.Errorf("model row %q: the name has whitespace", m.Name)
	}
	if !validRuntime(m.Runtime) {
		return fmt.Errorf("model row %q: runtime %q must be claude, pi, omp, agy or codex", m.Name, m.Runtime)
	}
	if m.Kind != ModelKindEndpoint && m.Kind != ModelKindCLI {
		return fmt.Errorf("model row %q: kind %q must be endpoint or cli", m.Name, m.Kind)
	}
	if m.Kind == ModelKindEndpoint && m.BaseURL != "" && !strings.HasPrefix(m.BaseURL, "http://") && !strings.HasPrefix(m.BaseURL, "https://") {
		return fmt.Errorf("model row %q: base URL %q must start with http:// or https://", m.Name, m.BaseURL)
	}
	if m.Effort != "" && m.Effort != "low" && m.Effort != "medium" && m.Effort != "high" && m.Effort != "xhigh" && m.Effort != "max" {
		return fmt.Errorf("model row %q: effort %q must be low, medium, high, xhigh or max", m.Name, m.Effort)
	}
	return nil
}
