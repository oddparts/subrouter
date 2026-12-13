package proxy

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestV2ModelNamesKeepUnqualifiedIDAndStableQualifiedCollision(t *testing.T) {
	names := newV2ModelNames(t.TempDir())
	first, err := names.assign([]v2ModelNameInput{{publisher: "kimi", wireID: "shared-model"}})
	if err != nil {
		t.Fatal(err)
	}
	if got := first[0].id; got != "shared-model" {
		t.Fatalf("first published ID = %q", got)
	}
	second, err := names.assign([]v2ModelNameInput{
		{publisher: "other", wireID: "shared-model"},
		{publisher: "kimi", wireID: "shared-model"},
	})
	if err != nil {
		t.Fatal(err)
	}
	byPublisher := map[string]v2NamedModel{}
	for i, input := range []v2ModelNameInput{{publisher: "other", wireID: "shared-model"}, {publisher: "kimi", wireID: "shared-model"}} {
		byPublisher[input.publisher] = second[i]
	}
	if byPublisher["kimi"].id != "shared-model" || byPublisher["other"].id != "other/shared-model" {
		t.Fatalf("conflicting IDs = kimi:%q other:%q", byPublisher["kimi"].id, byPublisher["other"].id)
	}
	if got := names.resolve("other/shared-model"); got != "other/shared-model" {
		t.Fatalf("qualified model lookup resolved to %q", got)
	}
	third, err := names.assign([]v2ModelNameInput{
		{publisher: "kimi", wireID: "shared-model"},
		{publisher: "other", wireID: "shared-model"},
	})
	if err != nil || third[0].id != "shared-model" || third[1].id != "other/shared-model" {
		t.Fatalf("reordered catalog reassigned names: %#v err=%v", third, err)
	}
}

func TestV2ModelNamesDisambiguateNewCollisionsDeterministically(t *testing.T) {
	first := newV2ModelNames("")
	second := newV2ModelNames("")
	inputs := []v2ModelNameInput{{publisher: "zeta", wireID: "same"}, {publisher: "alpha", wireID: "same"}}
	a, err := first.assign(inputs)
	if err != nil {
		t.Fatal(err)
	}
	b, err := second.assign([]v2ModelNameInput{inputs[1], inputs[0]})
	if err != nil {
		t.Fatal(err)
	}
	if a[0].id != "zeta/same" || a[1].id != "same" || b[0].id != "same" || b[1].id != "zeta/same" {
		t.Fatalf("source-local stable assignments = %#v / %#v", a, b)
	}
}

func TestV2ModelNamesUseOnlyVerifiedQwenAliases(t *testing.T) {
	names := newV2ModelNames("")
	qwen, err := names.assign([]v2ModelNameInput{
		{publisher: "qwen", wireID: "qwen4-max-preview"},
		{publisher: "qwen", wireID: "qwen4.0-max-preview"},
		{publisher: "qwen", wireID: "qwen4-max"},
		{publisher: "lookalike", wireID: "qwen4-max-preview"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if qwen[0].id != "qwen4-max" || qwen[1].id != qwen[0].id || qwen[2].id != qwen[0].id || qwen[3].id == qwen[0].id {
		t.Fatalf("Qwen exact variant map = %#v", qwen)
	}
	if names.resolve("qwen4-max") != "qwen4-max" || names.resolve("qwen4-max-preview") != "qwen4-max-preview" {
		t.Fatal("Qwen alias replaced a registered lookalike ID")
	}
	withoutLookalike := newV2ModelNames("")
	if _, err := withoutLookalike.assign([]v2ModelNameInput{{publisher: "qwen", wireID: "qwen4-max"}}); err != nil {
		t.Fatal(err)
	}
	for _, alias := range []string{"qwen4-max-preview", "qwen4.0-max-preview"} {
		if withoutLookalike.resolve(alias) != "qwen4-max" {
			t.Fatalf("verified Qwen spelling %q did not resolve", alias)
		}
	}
}

func TestV2ModelNamesMigrateStoredQwenPreviewAliases(t *testing.T) {
	data := emptyV2ModelNamesData()
	oldKey := v2ModelNameSourceKey("qwen", "qwen4-max-preview")
	data.Names[oldKey] = "qwen4-max-preview"
	data.Names[v2ModelNameSourceKey("qwen", "qwen4-max")] = "qwen4-max"
	data.Aliases[v2ModelAliasKey("qwen4-max-preview")] = "qwen4-max-preview"
	data.Aliases[v2ModelAliasKey("qwen4.0-max-preview")] = "qwen4-max-preview"
	got, err := assignV2ModelNames(&data, []v2ModelNameInput{{publisher: "qwen", wireID: "qwen4.0-max-preview"}}, []string{v2ModelNameSourceKey("qwen", "qwen4-max")}, []string{"qwen4-max"})
	if err != nil || got[0].id != "qwen4-max" {
		t.Fatalf("migrated Qwen name = %#v err=%v", got, err)
	}
	if _, exists := data.Names[oldKey]; exists {
		t.Fatal("legacy Qwen source mapping was not replaced")
	}
	for _, alias := range []string{"qwen4-max-preview", "qwen4.0-max-preview"} {
		if data.Aliases[v2ModelAliasKey(alias)] != "qwen4-max" {
			t.Fatalf("stored alias %q was not migrated", alias)
		}
	}
}

func TestV2ModelNamesPersistHashedMappings(t *testing.T) {
	dir := t.TempDir()
	input := v2ModelNameInput{publisher: "provider", wireID: "private-model-name"}
	first, err := newV2ModelNames(dir).assign([]v2ModelNameInput{input})
	if err != nil {
		t.Fatal(err)
	}
	second, err := newV2ModelNames(dir).assign([]v2ModelNameInput{input})
	if err != nil || second[0].id != first[0].id {
		t.Fatalf("model ID changed across store reload: %#v err=%v", second, err)
	}
	body, err := os.ReadFile(filepath.Join(dir, v2ModelNamesFile))
	if err != nil {
		t.Fatal(err)
	}
	if string(body) == "" || strings.Contains(string(body), "provider") {
		t.Fatalf("store contains raw publisher name: %s", body)
	}
}

func TestV2ModelNamesBoundStoreAndRejectLongSource(t *testing.T) {
	names := newV2ModelNames("")
	if _, err := names.assign([]v2ModelNameInput{{publisher: "provider", wireID: string(make([]byte, v2ModelNameMaxLength+1))}}); err == nil {
		t.Fatal("overlong model identifier was accepted")
	}
	if _, err := names.assign(make([]v2ModelNameInput, v2ModelNameMaxEntries+1)); err == nil {
		t.Fatal("over-limit model set was accepted")
	}
}

func TestV2ModelNamesDeduplicateRepeatedCatalogRowsBeforeCapacityCheck(t *testing.T) {
	inputs := make([]v2ModelNameInput, v2ModelNameMaxEntries)
	for i := range inputs {
		inputs[i] = v2ModelNameInput{publisher: "provider", wireID: "same-model", aliases: []string{"same-model"}}
	}
	got, err := newV2ModelNames("").assign(inputs)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(inputs) {
		t.Fatalf("got %d assignments for %d repeated rows", len(got), len(inputs))
	}
	for _, model := range got {
		if model.id != "same-model" || slices.Contains(model.aliases, model.id) {
			t.Fatalf("self alias or unstable ID: %#v", model)
		}
	}
}

func TestV2ModelStoreErrorDoesNotPublishNames(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, v2ModelNamesFile), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	inputs := []v2ModelNameInput{{publisher: "qwen", wireID: "qwen4-max-preview"}}
	if rows, err := newV2ModelNames(dir).assign(inputs); err == nil || len(rows) != 0 {
		t.Fatal("invalid store produced a usable assignment")
	}
	names := newV2ModelNames("")
	if _, err := names.assign(inputs); err != nil {
		t.Fatal(err)
	}
	if got := names.resolve("qwen4.0-max-preview"); got != "qwen4-max" {
		t.Fatalf("old spelling resolved to %q", got)
	}
}
