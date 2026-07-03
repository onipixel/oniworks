package validation_test

import (
	"strings"
	"testing"

	"github.com/onipixel/oniworks/framework/validation"
)

// ─────────────────── validator-level SetMessage ────────────────────

func TestSetMessageOverridesBuiltin(t *testing.T) {
	v := validation.New()
	v.SetMessage("required", "cannot be blank")

	type form struct {
		Name string `validate:"required" json:"name"`
	}
	err := v.Validate(&form{})
	if err == nil {
		t.Fatal("expected validation error")
	}
	errs := err.(validation.Errors)
	if got := errs["name"][0]; got != "cannot be blank" {
		t.Errorf("got %q, want %q", got, "cannot be blank")
	}
}

func TestSetMessagePlaceholders(t *testing.T) {
	v := validation.New()
	v.SetMessage("min", "{field} must have at least {param} characters")

	type form struct {
		Username string `validate:"min=5" json:"username"`
	}
	errs := v.Validate(&form{Username: "ab"}).(validation.Errors)
	want := "username must have at least 5 characters"
	if got := errs["username"][0]; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestSetMessageAppliesToValidateMap(t *testing.T) {
	v := validation.New()
	v.SetMessage("email", "{field} is not a valid address")

	errs := v.ValidateMap(map[string]any{"contact": "not-an-email"}, validation.Rules{
		"contact": "email",
	})
	if !errs.Any() {
		t.Fatal("expected validation error")
	}
	want := "contact is not a valid address"
	if got := errs["contact"][0]; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestSetMessageAppliesToCustomRules(t *testing.T) {
	v := validation.New()
	v.Register("phone", func(val any, _ string) string {
		return "bad phone"
	})
	v.SetMessage("phone", "{field} must be a phone number")

	errs := v.ValidateMap(map[string]any{"tel": "x"}, validation.Rules{"tel": "phone"})
	if got := errs["tel"][0]; got != "tel must be a phone number" {
		t.Errorf("got %q", got)
	}
}

func TestSetMessageDoesNotAffectOtherRules(t *testing.T) {
	v := validation.New()
	v.SetMessage("min", "custom min")

	type form struct {
		Name string `validate:"required" json:"name"`
	}
	errs := v.Validate(&form{}).(validation.Errors)
	if got := errs["name"][0]; got != "is required" {
		t.Errorf("built-in message clobbered: got %q, want %q", got, "is required")
	}
}

func TestSetMessageUsesNestedFieldName(t *testing.T) {
	v := validation.New()
	v.SetMessage("required", "{field} is missing")

	type address struct {
		City string `validate:"required" json:"city"`
	}
	type form struct {
		Address address `json:"address"`
	}
	errs := v.Validate(&form{}).(validation.Errors)
	if got := errs["address.city"][0]; got != "address.city is missing" {
		t.Errorf("got %q, want %q", got, "address.city is missing")
	}
}

// ─────────────────── per-field validate_msg tag ─────────────────────

func TestFieldTagMessageOverride(t *testing.T) {
	v := validation.New()

	type form struct {
		Name string `validate:"required" validate_msg:"required=Please enter your name" json:"name"`
	}
	errs := v.Validate(&form{}).(validation.Errors)
	if got := errs["name"][0]; got != "Please enter your name" {
		t.Errorf("got %q, want %q", got, "Please enter your name")
	}
}

func TestFieldTagMultipleRuleMessages(t *testing.T) {
	v := validation.New()

	type form struct {
		Name string `validate:"required,min=3" validate_msg:"required=Name is needed,min=Name needs {param}+ chars" json:"name"`
	}

	// required fires with its own message
	errs := v.Validate(&form{}).(validation.Errors)
	if got := errs["name"][0]; got != "Name is needed" {
		t.Errorf("required: got %q", got)
	}

	// min fires with its own message and the {param} placeholder filled
	errs = v.Validate(&form{Name: "ab"}).(validation.Errors)
	found := false
	for _, m := range errs["name"] {
		if m == "Name needs 3+ chars" {
			found = true
		}
	}
	if !found {
		t.Errorf("min: got %v, want to contain %q", errs["name"], "Name needs 3+ chars")
	}
}

func TestFieldTagMessageOnlyAffectsListedRules(t *testing.T) {
	v := validation.New()

	type form struct {
		Name string `validate:"required,min=3" validate_msg:"required=Name is needed" json:"name"`
	}
	// min has no tag override → built-in message
	errs := v.Validate(&form{Name: "ab"}).(validation.Errors)
	if got := errs["name"][0]; !strings.Contains(got, "at least 3 characters") {
		t.Errorf("min should keep built-in message, got %q", got)
	}
}

func TestFieldTagFieldPlaceholder(t *testing.T) {
	v := validation.New()

	type form struct {
		Email string `validate:"email" validate_msg:"email={field} looks wrong" json:"email"`
	}
	errs := v.Validate(&form{Email: "nope"}).(validation.Errors)
	if got := errs["email"][0]; got != "email looks wrong" {
		t.Errorf("got %q", got)
	}
}

// ─────────────────────────── precedence ────────────────────────────

func TestMessagePrecedenceFieldTagBeatsValidatorOverride(t *testing.T) {
	v := validation.New()
	v.SetMessage("required", "validator-level message")

	type form struct {
		Name  string `validate:"required" validate_msg:"required=field-tag message" json:"name"`
		Other string `validate:"required" json:"other"`
	}
	errs := v.Validate(&form{}).(validation.Errors)

	// Field tag wins on the tagged field...
	if got := errs["name"][0]; got != "field-tag message" {
		t.Errorf("name: got %q, want field-tag message", got)
	}
	// ...while the validator override still applies to untagged fields.
	if got := errs["other"][0]; got != "validator-level message" {
		t.Errorf("other: got %q, want validator-level message", got)
	}
}

func TestMessagePrecedenceBuiltinWhenNothingConfigured(t *testing.T) {
	v := validation.New()

	type form struct {
		Name string `validate:"required" json:"name"`
	}
	errs := v.Validate(&form{}).(validation.Errors)
	if got := errs["name"][0]; got != "is required" {
		t.Errorf("got %q, want built-in %q", got, "is required")
	}
}

// Passing input must produce no errors regardless of configured messages.
func TestMessagesDoNotAffectPassingValidation(t *testing.T) {
	v := validation.New()
	v.SetMessage("required", "boom")

	type form struct {
		Name string `validate:"required" validate_msg:"required=boom too" json:"name"`
	}
	if err := v.Validate(&form{Name: "ok"}); err != nil {
		t.Fatalf("expected pass, got %v", err)
	}
}
