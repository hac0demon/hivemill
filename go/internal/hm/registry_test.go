package hm

import (
	"path/filepath"
	"strings"
	"testing"
)

func price(v float64) *float64 { return &v }

// A registry row resolves to its runtime and kind; a project row wins over the default; a name no row carries is
// refused; and a row registered on another runtime refuses the role's runtime (the T-0001 judge failure).
func TestModelRegistry(t *testing.T) {
	s, err := CreateSQLite(filepath.Join(t.TempDir(), "factory.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	r := &Runner{Store: s}
	if err := s.SetCfg("local_base_url", "http://127.0.0.1:8080/v1"); err != nil {
		t.Fatal(err)
	}
	// the config's names and the defaults are seeded: a claude model is the claude cli, the simple model the pi endpoint
	row, ok, err := s.ModelRow("", "claude-opus-5-5")
	if err != nil || !ok {
		t.Fatalf("seeded claude-opus-5-5: %v %v", ok, err)
	}
	if row.Runtime != RuntimeClaude || row.Kind != ModelKindCLI {
		t.Fatalf("seeded row %+v", row)
	}
	simple, ok, err := s.ModelRow("", "local/inkling-2-mini")
	if err != nil || !ok {
		t.Fatalf("seeded simple model: %v %v", ok, err)
	}
	if simple.Runtime != RuntimePi || simple.Kind != ModelKindEndpoint || simple.ModelID != "inkling-2-mini" {
		t.Fatalf("simple row %+v", simple)
	}
	if simple.PriceInMtok == nil || *simple.PriceInMtok != 0 {
		t.Fatalf("a local endpoint is free, price %v", simple.PriceInMtok)
	}
	// an omp endpoint row resolves to its id and base URL
	if err := s.PutModelRow(ModelRow{Name: "deepseek-v4.1-flash", Runtime: RuntimeOmp, Kind: ModelKindEndpoint,
		ModelID: "deepseek-v4.1-flash", PriceInMtok: price(0.1), PriceOutMtok: price(0.2)}); err != nil {
		t.Fatal(err)
	}
	res, err := r.ResolveModel("", "deepseek-v4.1-flash")
	if err != nil {
		t.Fatal(err)
	}
	if res.Runtime != RuntimeOmp || res.Kind != ModelKindEndpoint || res.ModelID != "deepseek-v4.1-flash" ||
		res.BaseURL != "http://127.0.0.1:8080/v1" {
		t.Fatalf("resolved %+v", res)
	}
	// a project row wins over the default one
	if err := s.PutModelRow(ModelRow{Project: "www", Name: "deepseek-v4.1-flash", Runtime: RuntimeOmp,
		Kind: ModelKindEndpoint, BaseURL: "http://10.0.0.9:9000/v1"}); err != nil {
		t.Fatal(err)
	}
	if got, err := r.ResolveModel("www", "deepseek-v4.1-flash"); err != nil || got.BaseURL != "http://10.0.0.9:9000/v1" {
		t.Fatalf("project row base %q (%v)", got.BaseURL, err)
	}
	// a name no row carries resolves today's way (the local endpoint when a local URL is configured), so an old config
	// keeps working and only a registered row gates the runtime
	if got, err := r.ResolveModel("", "not-registered"); err != nil || got.Kind != ModelKindEndpoint || got.BaseURL != "http://127.0.0.1:8080/v1" {
		t.Fatalf("unregistered name: %+v (%v)", got, err)
	}
	// the runtime agreement: a claude model on omp, an omp model on agy
	if err := r.ModelRuntimeAgreement("", "claude-opus-5-5", RuntimeOmp); err == nil {
		t.Fatal("a claude model agreed with omp")
	}
	if err := r.ModelRuntimeAgreement("", "deepseek-v4.1-flash", RuntimeAgy); err == nil {
		t.Fatal("an omp model agreed with agy")
	}
	if err := r.ModelRuntimeAgreement("", "deepseek-v4.1-flash", RuntimeOmp); err != nil {
		t.Fatal(err)
	}
	if err := r.ModelRuntimeAgreement("", "unknown-name", RuntimeAgy); err != nil {
		t.Fatalf("an unregistered name is not refused: %v", err)
	}
	// a row CheckModelRow refuses never reaches the table
	if err := s.PutModelRow(ModelRow{Name: "bad", Runtime: "nope"}); err == nil {
		t.Fatal("an unknown runtime was written")
	}
	if err := s.PutModelRow(ModelRow{Name: "bad", Runtime: RuntimeOmp, Kind: "socket"}); err == nil {
		t.Fatal("an unknown kind was written")
	}
	if removed, err := s.RemoveModelRow("www", "deepseek-v4.1-flash"); err != nil || !removed {
		t.Fatalf("remove: %v %v", removed, err)
	}
}

// The judge refuses a model the registry registers on another runtime before it starts (T-0001 started an omp judge
// with claude-opus-5-5 twice), and an unregistered name stays accepted, so a new model is not gated by a missing row.
func TestJudgeModelRuntimeAgreement(t *testing.T) {
	s, err := CreateSQLite(filepath.Join(t.TempDir(), "factory.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	r := &Runner{Store: s}
	for _, k := range []string{"model", "risk_model", "runtime", "judge_runtime"} {
		_ = s.SetCfg(k, "")
	}
	if err := s.SetCfg("runtime", RuntimeOmp); err != nil {
		t.Fatal(err)
	}
	if err := s.SetCfg("model", "deepseek-v4.1-flash"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetCfg("judge_runtime", RuntimeAgy); err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.JudgeModelFor(RuntimeAgy, false); err != nil { // no row yet: accepted
		t.Fatalf("an unregistered judge model was refused: %v", err)
	}
	if err := s.PutModelRow(ModelRow{Name: "deepseek-v4.1-flash", Runtime: RuntimeOmp, Kind: ModelKindEndpoint}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.JudgeModelFor(RuntimeAgy, false); err == nil || !strings.Contains(err.Error(), "registered on runtime omp") {
		t.Fatalf("an omp model as an agy judge: %v", err)
	}
	if m, _, err := r.JudgeModelFor(RuntimeOmp, false); err != nil || m != "deepseek-v4.1-flash" {
		t.Fatalf("an omp model as an omp judge: %q %v", m, err)
	}
}
