package onepassword

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	sdk "github.com/1password/onepassword-sdk-go"
)

// fakeItems is an in-memory ItemStore holding one vault's items.
type fakeItems struct {
	vaults []sdk.VaultOverview
	items  []sdk.Item
	// calls records each method called, in order.
	calls []string
	// failCreate/failPut make CreateItem/PutItem fail with that error.
	failCreate, failPut error
	// conflicts makes the next n PutItem calls fail with a version conflict.
	conflicts int
}

func newFakeItems() *fakeItems {
	return &fakeItems{vaults: []sdk.VaultOverview{{ID: "vlt1", Title: DefaultVault}, {ID: "vlt2", Title: "Private"}}}
}

func (f *fakeItems) ListVaults(context.Context) ([]sdk.VaultOverview, error) {
	f.calls = append(f.calls, "ListVaults")
	return f.vaults, nil
}

func (f *fakeItems) ListItems(_ context.Context, vaultID string) ([]sdk.ItemOverview, error) {
	f.calls = append(f.calls, "ListItems")
	var out []sdk.ItemOverview
	for _, it := range f.items {
		if it.VaultID == vaultID {
			out = append(out, sdk.ItemOverview{ID: it.ID, Title: it.Title, VaultID: it.VaultID, State: sdk.ItemStateActive})
		}
	}
	return out, nil
}

func (f *fakeItems) GetItem(_ context.Context, vaultID, itemID string) (sdk.Item, error) {
	f.calls = append(f.calls, "GetItem")
	for _, it := range f.items {
		if it.VaultID == vaultID && it.ID == itemID {
			return it, nil
		}
	}
	return sdk.Item{}, errors.New("item not found")
}

func (f *fakeItems) CreateItem(_ context.Context, p sdk.ItemCreateParams) (sdk.Item, error) {
	f.calls = append(f.calls, "CreateItem")
	if f.failCreate != nil {
		return sdk.Item{}, f.failCreate
	}
	it := sdk.Item{ID: fmt.Sprintf("item%d", len(f.items)+1), Title: p.Title, Category: p.Category, VaultID: p.VaultID, Fields: p.Fields, Sections: p.Sections, Version: 1}
	f.items = append(f.items, it)
	return it, nil
}

func (f *fakeItems) PutItem(_ context.Context, item sdk.Item) (sdk.Item, error) {
	f.calls = append(f.calls, "PutItem")
	if f.failPut != nil {
		return sdk.Item{}, f.failPut
	}
	for i, it := range f.items {
		if it.VaultID == item.VaultID && it.ID == item.ID {
			if f.conflicts > 0 {
				f.conflicts--
				f.items[i].Version++
				return sdk.Item{}, errors.New("incorrect item version")
			}
			if item.Version != it.Version {
				return sdk.Item{}, errors.New("incorrect item version")
			}
			item.Version++
			f.items[i] = item
			return item, nil
		}
	}
	return sdk.Item{}, errors.New("item not found")
}

func (f *fakeItems) writes() int {
	n := 0
	for _, c := range f.calls {
		if c == "CreateItem" || c == "PutItem" {
			n++
		}
	}
	return n
}

// fieldValue returns the value of the field titled title of the only item.
func (f *fakeItems) fieldValue(t *testing.T, title string) string {
	t.Helper()
	if len(f.items) != 1 {
		t.Fatalf("%d items in the vault, want 1", len(f.items))
	}
	fl, ok := field(&f.items[0], title)
	if !ok {
		t.Fatalf("item has no %q field: %+v", title, f.items[0].Fields)
	}
	return fl.Value
}

const vaultSecret = "po_tok-do-not-leak-0123456789"

func TestVaultName(t *testing.T) {
	if got := VaultName(envMap(nil)); got != "workingman" {
		t.Errorf("VaultName() = %q, want workingman", got)
	}
	if got := VaultName(nil); got != DefaultVault {
		t.Errorf("VaultName(nil) = %q", got)
	}
	if got := VaultName(envMap(map[string]string{EnvVault: " other\n"})); got != "other" {
		t.Errorf("VaultName with %s = %q, want other", EnvVault, got)
	}
	if got := VaultName(envMap(map[string]string{EnvVault: "  "})); got != DefaultVault {
		t.Errorf("VaultName with blank %s = %q", EnvVault, got)
	}
}

func TestVaultGetMissing(t *testing.T) {
	f := newFakeItems()
	_, err := Vault{Items: f, Name: DefaultVault}.Get(context.Background(), PostOfficeTokenKey)
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get of a missing key = %v, want ErrNotFound", err)
	}
	if !strings.Contains(err.Error(), PostOfficeTokenKey) {
		t.Errorf("error %q does not name the key", err)
	}
}

func TestVaultGetItemWithoutValueField(t *testing.T) {
	f := newFakeItems()
	f.items = []sdk.Item{{ID: "i1", Title: PostOfficeTokenKey, VaultID: "vlt1", Category: sdk.ItemCategoryPassword,
		Fields: []sdk.ItemField{{ID: "password", Title: "password", FieldType: sdk.ItemFieldTypeConcealed, Value: "x"}}}}
	_, err := Vault{Items: f, Name: DefaultVault}.Get(context.Background(), PostOfficeTokenKey)
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get of an item with no value field = %v, want ErrNotFound", err)
	}
}

func TestVaultMissingVault(t *testing.T) {
	f := newFakeItems()
	v := Vault{Items: f, Name: "nope"}
	_, err := v.Get(context.Background(), PostOfficeTokenKey)
	if err == nil || errors.Is(err, ErrNotFound) {
		t.Fatalf("Get in an inaccessible vault = %v, want an error other than ErrNotFound", err)
	}
	for _, want := range []string{`"nope"`, `"workingman"`, EnvVault} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not mention %s", err, want)
		}
	}
	if _, err := v.Set(context.Background(), PostOfficeTokenKey, vaultSecret); err == nil || strings.Contains(err.Error(), vaultSecret) {
		t.Errorf("Set in an inaccessible vault = %v", err)
	}
}

func TestVaultSetCreates(t *testing.T) {
	f := newFakeItems()
	v := Vault{Items: f, Name: DefaultVault}
	ch, err := v.Set(context.Background(), PostOfficeTokenKey, vaultSecret)
	if err != nil || ch != Created {
		t.Fatalf("Set = %v, %v; want Created", ch, err)
	}
	it := f.items[0]
	if it.Title != PostOfficeTokenKey || it.VaultID != "vlt1" || it.Category != sdk.ItemCategoryPassword {
		t.Errorf("created item %q in %q (%s), want %q in vlt1 (Password)", it.Title, it.VaultID, it.Category, PostOfficeTokenKey)
	}
	fl, _ := field(&it, valueField)
	if fl.Value != vaultSecret || fl.FieldType != sdk.ItemFieldTypeConcealed || fl.SectionID == nil || *fl.SectionID != sectionID {
		t.Errorf("value field = %+v; want the secret, concealed, in section %q", fl, sectionID)
	}
	if got := f.fieldValue(t, passwordField); got != passwordPlaceholder {
		t.Errorf("password field = %q, want the placeholder (not the secret)", got)
	}
	if _, had := field(&it, encodingField); had {
		t.Error("plain-text secret got an encoding field")
	}
	got, err := v.Get(context.Background(), PostOfficeTokenKey)
	if err != nil || got != vaultSecret {
		t.Fatalf("Get after Set = %q, %v", got, err)
	}
}

func TestVaultSetUpdatesWhenDifferent(t *testing.T) {
	f := newFakeItems()
	v := Vault{Items: f, Name: DefaultVault}
	if _, err := v.Set(context.Background(), PostOfficeTokenKey, "old-token"); err != nil {
		t.Fatal(err)
	}
	// A field added by hand is kept.
	f.items[0].Fields = append(f.items[0].Fields, sdk.ItemField{ID: "note", Title: "note", FieldType: sdk.ItemFieldTypeText, Value: "keep me"})
	f.calls = nil
	ch, err := v.Set(context.Background(), PostOfficeTokenKey, vaultSecret)
	if err != nil || ch != Updated {
		t.Fatalf("Set = %v, %v; want Updated", ch, err)
	}
	if f.writes() != 1 || len(f.items) != 1 {
		t.Errorf("calls %v, %d items; want one PutItem of the one item", f.calls, len(f.items))
	}
	if got := f.fieldValue(t, valueField); got != vaultSecret {
		t.Errorf("value = %q after update", got)
	}
	if got := f.fieldValue(t, "note"); got != "keep me" {
		t.Errorf("unrelated field lost: %q", got)
	}
}

func TestVaultSetNoOpWhenEqual(t *testing.T) {
	f := newFakeItems()
	v := Vault{Items: f, Name: DefaultVault}
	if _, err := v.Set(context.Background(), PostOfficeTokenKey, vaultSecret); err != nil {
		t.Fatal(err)
	}
	f.calls = nil
	ch, err := v.Set(context.Background(), PostOfficeTokenKey, vaultSecret)
	if err != nil || ch != Unchanged {
		t.Fatalf("Set = %v, %v; want Unchanged", ch, err)
	}
	if f.writes() != 0 {
		t.Errorf("Set of an equal value wrote: %v", f.calls)
	}
}

// TestVaultSetAddsMissingField covers an item made by hand (e.g. in the
// 1Password app) without a "value" field.
func TestVaultSetAddsMissingField(t *testing.T) {
	f := newFakeItems()
	f.items = []sdk.Item{{ID: "i1", Title: PostOfficeTokenKey, VaultID: "vlt1", Category: sdk.ItemCategoryPassword, Version: 3,
		Fields: []sdk.ItemField{{ID: "password", Title: "password", FieldType: sdk.ItemFieldTypeConcealed, Value: "x"}}}}
	ch, err := Vault{Items: f, Name: "vlt1"}.Set(context.Background(), PostOfficeTokenKey, vaultSecret)
	if err != nil || ch != Updated {
		t.Fatalf("Set = %v, %v; want Updated", ch, err)
	}
	if got := f.fieldValue(t, valueField); got != vaultSecret {
		t.Errorf("value = %q", got)
	}
	if got := f.fieldValue(t, passwordField); got != passwordPlaceholder {
		t.Errorf("password = %q", got)
	}
}

func TestVaultSetRetriesVersionConflict(t *testing.T) {
	f := newFakeItems()
	v := Vault{Items: f, Name: DefaultVault}
	if _, err := v.Set(context.Background(), PostOfficeTokenKey, "old"); err != nil {
		t.Fatal(err)
	}
	f.conflicts = 1
	if ch, err := v.Set(context.Background(), PostOfficeTokenKey, vaultSecret); err != nil || ch != Updated {
		t.Fatalf("Set = %v, %v; want Updated after re-reading", ch, err)
	}
	if got := f.fieldValue(t, valueField); got != vaultSecret {
		t.Errorf("value = %q", got)
	}
}

func TestVaultBinaryValueRoundTrips(t *testing.T) {
	f := newFakeItems()
	v := Vault{Items: f, Name: DefaultVault}
	bin := "a\x00b\xff"
	if _, err := v.Set(context.Background(), PostOfficeTokenKey, bin); err != nil {
		t.Fatal(err)
	}
	if got := f.fieldValue(t, encodingField); got != encodingB64 {
		t.Errorf("encoding = %q", got)
	}
	if got, err := v.Get(context.Background(), PostOfficeTokenKey); err != nil || got != bin {
		t.Errorf("Get = %q, %v", got, err)
	}
	if ch, _ := v.Set(context.Background(), PostOfficeTokenKey, bin); ch != Unchanged {
		t.Errorf("re-Set of the binary value = %v, want Unchanged", ch)
	}
	if _, err := v.Set(context.Background(), PostOfficeTokenKey, "text"); err != nil {
		t.Fatal(err)
	}
	if got := f.fieldValue(t, encodingField); got != "" {
		t.Errorf("encoding = %q after storing text, want cleared", got)
	}
}

func TestVaultDuplicateTitles(t *testing.T) {
	f := newFakeItems()
	for _, id := range []string{"i1", "i2"} {
		f.items = append(f.items, sdk.Item{ID: id, Title: PostOfficeTokenKey, VaultID: "vlt1"})
	}
	v := Vault{Items: f, Name: DefaultVault}
	if _, err := v.Get(context.Background(), PostOfficeTokenKey); err == nil || errors.Is(err, ErrNotFound) {
		t.Errorf("Get with duplicate titles = %v, want an error", err)
	}
	if _, err := v.Set(context.Background(), PostOfficeTokenKey, vaultSecret); err == nil || f.writes() != 0 {
		t.Errorf("Set with duplicate titles = %v (calls %v), want an error and no write", err, f.calls)
	}
}

// TestVaultErrorsNeverIncludeSecret drives the write failures with SDK
// errors that echo the value.
func TestVaultErrorsNeverIncludeSecret(t *testing.T) {
	echo := errors.New("invalid field value " + vaultSecret)

	f := newFakeItems()
	f.failCreate = echo
	_, err := Vault{Items: f, Name: DefaultVault}.Set(context.Background(), PostOfficeTokenKey, vaultSecret)
	checkRedacted(t, "create", err, echo)

	f = newFakeItems()
	v := Vault{Items: f, Name: DefaultVault}
	if _, err := v.Set(context.Background(), PostOfficeTokenKey, "old"); err != nil {
		t.Fatal(err)
	}
	f.failPut = echo
	_, err = v.Set(context.Background(), PostOfficeTokenKey, vaultSecret)
	checkRedacted(t, "update", err, echo)
}

func checkRedacted(t *testing.T, what string, err, sdkErr error) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s succeeded despite the SDK error", what)
	}
	if strings.Contains(err.Error(), vaultSecret) {
		t.Errorf("%s error leaks the secret: %v", what, err)
	}
	if !errors.Is(err, sdkErr) {
		t.Errorf("%s error does not wrap the SDK error", what)
	}
	for _, want := range []string{"[REDACTED]", PostOfficeTokenKey, DefaultVault} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("%s error %q does not mention %q", what, err, want)
		}
	}
}
