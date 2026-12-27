package install

import (
	"encoding/json"
	"reflect"
	"slices"
	"testing"
)

func TestBundleAndNativeRecipeStructsAreFrozen(t *testing.T) {
	b := testBundle()
	raw, err := json.Marshal(b)
	if err != nil {
		t.Fatal(err)
	}
	var bundleObj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &bundleObj); err != nil {
		t.Fatal(err)
	}
	gotBundleKeys := make([]string, 0, len(bundleObj))
	for k := range bundleObj {
		gotBundleKeys = append(gotBundleKeys, k)
	}
	slices.Sort(gotBundleKeys)
	wantBundleKeys := []string{
		"application_template",
		"assets_template",
		"bootstrap_template",
		"images",
		"lambda_code",
		"lifecycle_template",
		"native_recipe",
		"native_tools",
		"native_worker_sha256",
		"prepared_images",
		"schema",
		"version",
	}
	if !reflect.DeepEqual(gotBundleKeys, wantBundleKeys) {
		t.Fatalf("Bundle JSON keys changed: got %v want %v", gotBundleKeys, wantBundleKeys)
	}

	decoded, err := DecodeBundle(raw)
	if err != nil {
		t.Fatalf("DecodeBundle failed: %v", err)
	}
	if decoded.ID() != b.ID() || len(b.ID()) != 64 {
		t.Fatalf("Bundle.ID() not deterministic: %q vs %q", decoded.ID(), b.ID())
	}
	if decoded.NativeTools.ID() != b.NativeTools.ID() || b.NativeRecipe != b.NativeTools.ID() {
		t.Fatalf("NativeRecipe.ID() not deterministic: %q vs %q", decoded.NativeTools.ID(), b.NativeTools.ID())
	}

	var recipeObj map[string]json.RawMessage
	if err := json.Unmarshal(bundleObj["native_tools"], &recipeObj); err != nil {
		t.Fatal(err)
	}
	gotRecipeKeys := make([]string, 0, len(recipeObj))
	for k := range recipeObj {
		gotRecipeKeys = append(gotRecipeKeys, k)
	}
	slices.Sort(gotRecipeKeys)
	wantRecipeKeys := []string{"providers", "schema"}
	if !reflect.DeepEqual(gotRecipeKeys, wantRecipeKeys) {
		t.Fatalf("NativeRecipe JSON keys changed: got %v want %v", gotRecipeKeys, wantRecipeKeys)
	}

	var providers map[string]map[string]json.RawMessage
	if err := json.Unmarshal(recipeObj["providers"], &providers); err != nil {
		t.Fatal(err)
	}
	wantToolKeysWithPayload := []string{
		"destination", "env", "format", "max_download_bytes",
		"max_extracted_bytes", "max_files", "member",
		"payload_sha256", "sha256", "url", "version",
	}
	wantToolKeysWithoutPayload := []string{
		"destination", "env", "format", "max_download_bytes",
		"max_extracted_bytes", "max_files", "member",
		"sha256", "url", "version",
	}
	for name, tool := range providers {
		gotToolKeys := make([]string, 0, len(tool))
		for k := range tool {
			gotToolKeys = append(gotToolKeys, k)
		}
		slices.Sort(gotToolKeys)
		want := wantToolKeysWithoutPayload
		if b.NativeTools.Providers[name].PayloadSHA256 != "" {
			want = wantToolKeysWithPayload
		}
		if !reflect.DeepEqual(gotToolKeys, want) {
			t.Fatalf("NativeTool[%s] JSON keys changed: got %v want %v", name, gotToolKeys, want)
		}
	}
}
