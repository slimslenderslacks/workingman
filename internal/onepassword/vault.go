package onepassword

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	sdk "github.com/1password/onepassword-sdk-go"
)

// EnvVault overrides DefaultVault, as it does for standalone-codemode (its
// gateway.env sets it).
const EnvVault = "OP_VAULT"

// DefaultVault is the vault standalone-codemode keeps its secrets in when
// `standalone-codemode-setup` is run without --vault.
const DefaultVault = "workingman"

// PostOfficeTokenKey is the standalone-codemode secret key of the
// post-office bearer token; the gateway's post-office catalog entry sends it
// as ${post_office_token}.
const PostOfficeTokenKey = "mcp/post-office/post_office_token"

// VaultName returns the vault to use: getenv(EnvVault) when set and not
// blank, else DefaultVault. A nil getenv means DefaultVault.
func VaultName(getenv func(string) string) string {
	if getenv != nil {
		if v := strings.TrimSpace(getenv(EnvVault)); v != "" {
			return v
		}
	}
	return DefaultVault
}

// ErrNotFound is returned (wrapped) by Vault.Get when the vault has no item
// titled with the key, or the item has no "value" field.
var ErrNotFound = errors.New("onepassword: secret not found")

// ItemStore is the part of the SDK client Vault uses: the item and vault
// calls, by ID. NewItemStore adapts a *onepassword.Client; tests pass a fake.
type ItemStore interface {
	// ListVaults is Vaults().List.
	ListVaults(ctx context.Context) ([]sdk.VaultOverview, error)
	// ListItems is Items().List of the vault's active items.
	ListItems(ctx context.Context, vaultID string) ([]sdk.ItemOverview, error)
	// GetItem is Items().Get.
	GetItem(ctx context.Context, vaultID, itemID string) (sdk.Item, error)
	// CreateItem is Items().Create.
	CreateItem(ctx context.Context, params sdk.ItemCreateParams) (sdk.Item, error)
	// PutItem is Items().Put: it replaces the item and fails if
	// item.Version is not the item's current version.
	PutItem(ctx context.Context, item sdk.Item) (sdk.Item, error)
}

// NewItemStore returns the ItemStore backed by an authenticated client.
func NewItemStore(c *sdk.Client) ItemStore { return clientItems{c} }

type clientItems struct{ c *sdk.Client }

func (s clientItems) ListVaults(ctx context.Context) ([]sdk.VaultOverview, error) {
	return s.c.Vaults().List(ctx)
}

func (s clientItems) ListItems(ctx context.Context, vaultID string) ([]sdk.ItemOverview, error) {
	return s.c.Items().List(ctx, vaultID,
		sdk.NewItemListFilterTypeVariantByState(&sdk.ItemListFilterByStateInner{Active: true}))
}

func (s clientItems) GetItem(ctx context.Context, vaultID, itemID string) (sdk.Item, error) {
	return s.c.Items().Get(ctx, vaultID, itemID)
}

func (s clientItems) CreateItem(ctx context.Context, params sdk.ItemCreateParams) (sdk.Item, error) {
	return s.c.Items().Create(ctx, params)
}

func (s clientItems) PutItem(ctx context.Context, item sdk.Item) (sdk.Item, error) {
	return s.c.Items().Put(ctx, item)
}

// The item layout standalone-codemode's internal/opstore reads and writes;
// see the package doc.
const (
	valueField    = "value"
	encodingField = "encoding"
	encodingB64   = "base64"
	// passwordField is the ID and title of a Password item's built-in
	// password field, which 1Password requires to be non-empty; it holds
	// passwordPlaceholder, never the secret.
	passwordField       = "password"
	passwordPlaceholder = "opstore: the secret is in the value field"
	sectionID           = "opstore"
	sectionTitle        = "opstore"
)

// Change is what Vault.Set did.
type Change int

const (
	// Unchanged: the vault already held the value; nothing was written.
	Unchanged Change = iota
	// Created: a new item was created.
	Created
	// Updated: an existing item's value was replaced (or its missing
	// "value" field added).
	Updated
)

func (c Change) String() string {
	switch c {
	case Unchanged:
		return "unchanged"
	case Created:
		return "created"
	case Updated:
		return "updated"
	}
	return fmt.Sprintf("Change(%d)", int(c))
}

// Vault reads and writes standalone-codemode secrets in one 1Password vault.
// Errors name the vault and key, never the secret.
type Vault struct {
	// Items is the SDK (NewItemStore) or a fake.
	Items ItemStore
	// Name is the vault's title or ID (VaultName).
	Name string
}

// Get returns the secret at key, or an error wrapping ErrNotFound when it is
// missing.
func (v Vault) Get(ctx context.Context, key string) (string, error) {
	vaultID, err := v.vaultID(ctx)
	if err != nil {
		return "", err
	}
	item, err := v.find(ctx, vaultID, key)
	if err != nil {
		return "", err
	}
	if item == nil {
		return "", fmt.Errorf("%w: no item titled %q in 1Password vault %q", ErrNotFound, key, v.Name)
	}
	val, ok, err := decode(item)
	if err != nil {
		return "", fmt.Errorf("onepassword: item %q in vault %q: %w", key, v.Name, err)
	}
	if !ok {
		return "", fmt.Errorf("%w: item %q in 1Password vault %q has no %q field", ErrNotFound, key, v.Name, valueField)
	}
	return val, nil
}

// Set makes the secret at key equal value: it creates the item when it is
// missing, adds or replaces its "value" field when that is missing or
// differs, and writes nothing when it already matches.
func (v Vault) Set(ctx context.Context, key, value string) (Change, error) {
	vaultID, err := v.vaultID(ctx)
	if err != nil {
		return Unchanged, err
	}
	item, err := v.find(ctx, vaultID, key)
	if err != nil {
		return Unchanged, err
	}
	text, enc := encode(value)
	if item == nil {
		draft := overlay(sdk.Item{Category: sdk.ItemCategoryPassword}, text, enc)
		_, err := v.Items.CreateItem(ctx, sdk.ItemCreateParams{
			Category: draft.Category,
			VaultID:  vaultID,
			Title:    key,
			Fields:   draft.Fields,
			Sections: draft.Sections,
		})
		if err != nil {
			return Unchanged, v.sdkError(fmt.Sprintf("creating item %q", key), err, value)
		}
		return Created, nil
	}
	if cur, ok, err := decode(item); err == nil && ok && cur == value {
		return Unchanged, nil
	}
	_, err = v.Items.PutItem(ctx, overlay(*item, text, enc))
	if err != nil && isVersionConflict(err) {
		// Changed since it was read: overwrite the current version.
		var fresh sdk.Item
		if fresh, err = v.Items.GetItem(ctx, item.VaultID, item.ID); err == nil {
			_, err = v.Items.PutItem(ctx, overlay(fresh, text, enc))
		}
	}
	if err != nil {
		return Unchanged, v.sdkError(fmt.Sprintf("updating item %q", key), err, value)
	}
	return Updated, nil
}

// vaultID resolves v.Name, a vault ID or title, to the vault's ID.
func (v Vault) vaultID(ctx context.Context) (string, error) {
	vaults, err := v.Items.ListVaults(ctx)
	if err != nil {
		return "", v.sdkError("listing vaults", err, "")
	}
	var ids, seen []string
	for _, vo := range vaults {
		if vo.ID == v.Name {
			return vo.ID, nil
		}
		if vo.Title == v.Name {
			ids = append(ids, vo.ID)
		}
		seen = append(seen, fmt.Sprintf("%q", vo.Title))
	}
	switch len(ids) {
	case 1:
		return ids[0], nil
	case 0:
		slices.Sort(seen)
		can := "none"
		if len(seen) > 0 {
			can = strings.Join(seen, ", ")
		}
		return "", fmt.Errorf("onepassword: 1Password vault %q is not one the service account can access (it can access: %s); run `standalone-codemode-setup --vault %s`, or set %s to the vault standalone-codemode uses", v.Name, can, v.Name, EnvVault)
	}
	return "", fmt.Errorf("onepassword: more than one 1Password vault is titled %q; set %s to its ID", v.Name, EnvVault)
}

// find returns the active item titled key in the vault, or nil when there is
// none. A title held by more than one item is an error.
func (v Vault) find(ctx context.Context, vaultID, key string) (*sdk.Item, error) {
	items, err := v.Items.ListItems(ctx, vaultID)
	if err != nil {
		return nil, v.sdkError("listing items", err, "")
	}
	var match []sdk.ItemOverview
	for _, it := range items {
		if it.Title == key && it.State != sdk.ItemStateArchived {
			match = append(match, it)
		}
	}
	switch len(match) {
	case 0:
		return nil, nil
	case 1:
	default:
		return nil, fmt.Errorf("onepassword: more than one item in 1Password vault %q is titled %q (%d found); delete the extra ones", v.Name, key, len(match))
	}
	id := match[0].VaultID
	if id == "" {
		id = vaultID
	}
	item, err := v.Items.GetItem(ctx, id, match[0].ID)
	if err != nil {
		return nil, v.sdkError(fmt.Sprintf("reading item %q", key), err, "")
	}
	return &item, nil
}

// sdkError wraps an SDK failure doing what, with secret redacted from its
// message.
func (v Vault) sdkError(what string, err error, secret string) error {
	return &vaultError{err: err, msg: fmt.Sprintf("onepassword: %s in 1Password vault %q: %s; the service account needs read and write access to the vault", what, v.Name, redact(err.Error(), secret))}
}

// vaultError is an SDK failure whose message has the secret redacted; Unwrap
// still reaches the SDK error.
type vaultError struct {
	err error
	msg string
}

func (e *vaultError) Error() string { return e.msg }
func (e *vaultError) Unwrap() error { return e.err }

// isVersionConflict reports whether a Put failed because the item changed
// since it was read.
func isVersionConflict(err error) bool {
	return strings.Contains(strings.ToLower(err.Error()), "incorrect item version")
}

// field returns item's first field titled title.
func field(item *sdk.Item, title string) (sdk.ItemField, bool) {
	for _, f := range item.Fields {
		if f.Title == title {
			return f, true
		}
	}
	return sdk.ItemField{}, false
}

// decode returns the secret in item's "value" field, and whether it has one.
func decode(item *sdk.Item) (string, bool, error) {
	f, ok := field(item, valueField)
	if !ok {
		return "", false, nil
	}
	if enc, ok := field(item, encodingField); ok && enc.Value == encodingB64 {
		b, err := base64.StdEncoding.DecodeString(f.Value)
		if err != nil {
			return "", true, errors.New("decoding the base64 value failed")
		}
		return string(b), true, nil
	}
	return f.Value, true, nil
}

// encode returns value as stored: as is when it is valid UTF-8 without NUL,
// else base64 with enc set.
func encode(value string) (text, enc string) {
	if !utf8.ValidString(value) || bytes.IndexByte([]byte(value), 0) >= 0 {
		return base64.StdEncoding.EncodeToString([]byte(value)), encodingB64
	}
	return value, ""
}

// overlay returns item with text in its concealed "value" field, the
// "encoding" field set or cleared, and on a Password item the built-in
// password holding the placeholder. Fields are matched by title and keep
// their ID and section; new ones go in the "opstore" section. item itself is
// not modified.
func overlay(item sdk.Item, text, enc string) sdk.Item {
	item.Fields = slices.Clone(item.Fields)
	item.Sections = slices.Clone(item.Sections)
	set := func(title string, typ sdk.ItemFieldType, value string) {
		for i := range item.Fields {
			if item.Fields[i].Title == title {
				item.Fields[i].FieldType, item.Fields[i].Value = typ, value
				return
			}
		}
		if !slices.ContainsFunc(item.Sections, func(s sdk.ItemSection) bool { return s.ID == sectionID }) {
			item.Sections = append(item.Sections, sdk.ItemSection{ID: sectionID, Title: sectionTitle})
		}
		sec := sectionID
		item.Fields = append(item.Fields, sdk.ItemField{
			ID: freeFieldID(item.Fields, title), Title: title, SectionID: &sec, FieldType: typ, Value: value,
		})
	}
	set(valueField, sdk.ItemFieldTypeConcealed, text)
	if _, had := field(&item, encodingField); enc != "" || had {
		set(encodingField, sdk.ItemFieldTypeText, enc)
	}
	if item.Category == sdk.ItemCategoryPassword {
		i := slices.IndexFunc(item.Fields, func(f sdk.ItemField) bool { return f.ID == passwordField })
		if i < 0 {
			item.Fields = append(item.Fields, sdk.ItemField{ID: passwordField, Title: passwordField, FieldType: sdk.ItemFieldTypeConcealed})
			i = len(item.Fields) - 1
		}
		item.Fields[i].Value = passwordPlaceholder
	}
	return item
}

// freeFieldID returns want, or want with a numeric suffix, whichever no field
// in fields (nor the built-in password) already has as its ID.
func freeFieldID(fields []sdk.ItemField, want string) string {
	taken := func(id string) bool {
		return id == passwordField || slices.ContainsFunc(fields, func(f sdk.ItemField) bool { return f.ID == id })
	}
	id := want
	for n := 2; taken(id); n++ {
		id = fmt.Sprintf("%s_%d", want, n)
	}
	return id
}
