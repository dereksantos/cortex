// webui_models_test.go — M5.2d: the models view-model (GOAL.md §6 M5.2,
// split into M5.2a/b/c/d per STATE.md). Golden-pins the exact JSON shape
// buildModelsViewModel produces over a fixed config+fleet fixture, following
// the "golden-pinned = literal string in a test" convention established at
// M1.5/M2.5/M5.2a/M5.2b/M5.2c.
package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// fixedRoleFleet is deliberately small: one fleet entry tagged "embedder"
// (MaxInput 0, so applyFleet's Window-fill never fires — keeps the golden
// simple), so role "embed" is picked from the fleet ("fleet-auto") while
// "code" is "configured" when set and "unbound" when not.
var fixedRoleFleet = Fleet{"embed-model": {Role: "embedder"}}

func TestBuildModelsViewModelGolden(t *testing.T) {
	configPath := filepath.Join(t.TempDir(), "config.json")
	cfgBody := `{"backend":{"endpoint":"http://fixture:9999","key_env":"CORTEX_TEST_MODELS_VM_KEY"},"models":{"code":{"model":"coder-explicit"}}}`
	if err := os.WriteFile(configPath, []byte(cfgBody), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	t.Setenv("CORTEX_TEST_MODELS_VM_KEY", "super-secret-vm-value")

	cfg := loadMergedConfig(configPath, "")
	vm := buildModelsViewModel(cfg, fixedRoleFleet)

	got, err := json.Marshal(vm)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}

	const keyEnv = `"key_env":"CORTEX_TEST_MODELS_VM_KEY"`
	row := func(role, model, thinking, source string) string {
		return `{"role":"` + role + `","binding":{"endpoint":"http://fixture:9999","model":"` + model +
			`","window":0,"max_tokens":0,"temperature":null,` + keyEnv + `,"key_service":"","thinking":` + thinking +
			`},"source":"` + source + `"}`
	}

	want := `{"bindings":[` +
		// code defaults to "on" (2026-07-17: deliberation on by default);
		// coder-explicit isn't in the fixture fleet, so no degradation runs
		// and the role default rides through.
		row("code", "coder-explicit", `"on"`, "configured") + "," +
		row("embed", "embed-model", "null", "fleet-auto") +
		`],"fleet":{"embed-model":{"MaxInput":0,"Role":"embedder","Silicon":"",` +
		`"Thinking":false,"SwapGroup":"","AlwaysWarm":false,"Experimental":false}}}`

	if string(got) != want {
		t.Errorf("models view-model JSON =\n%s\nwant\n%s", got, want)
	}
	if strings.Contains(string(got), "super-secret-vm-value") {
		t.Fatalf("view-model leaked resolved key material: %s", got)
	}
}

func TestBuildModelsViewModelNilConfig(t *testing.T) {
	vm := buildModelsViewModel(nil, fixedRoleFleet)
	got := map[string]string{}
	for _, b := range vm.Bindings {
		got[b.Role] = b.Source + ":" + b.Binding.Model
	}
	want := map[string]string{"code": bindingSourceUnbound + ":", "embed": bindingSourceFleetAuto + ":embed-model"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("bindings = %v, want %v", got, want)
	}
}

func TestBuildModelsViewModelRolesSortedAlphabetically(t *testing.T) {
	// study is listed only because this config still sets the retired role.
	vm := buildModelsViewModel(&Config{Models: map[string]ModelSpec{roleStudy: {Model: "s"}}}, Fleet{})
	var roles []string
	for _, b := range vm.Bindings {
		roles = append(roles, b.Role)
	}
	want := []string{"code", "embed", "study"}
	if len(roles) != len(want) {
		t.Fatalf("roles = %v, want %v", roles, want)
	}
	for i := range want {
		if roles[i] != want[i] {
			t.Errorf("roles[%d] = %q, want %q (want alphabetical order): got %v", i, roles[i], want[i], roles)
		}
	}
}
