package validation

import "testing"

type benchUser struct {
	Name     string `validate:"required,min=2,max=64"`
	Email    string `validate:"required,email"`
	Age      int    `validate:"min=13,max=120"`
	Website  string `validate:"url"`
	Password string `validate:"required,min=8"`
}

func BenchmarkValidateStructValid(b *testing.B) {
	u := benchUser{
		Name:     "Alice Example",
		Email:    "alice@example.com",
		Age:      30,
		Website:  "https://example.com",
		Password: "s3cret-password",
	}
	v := New()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := v.Validate(&u); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkValidateStructInvalid(b *testing.B) {
	u := benchUser{Name: "A", Email: "not-an-email", Age: 5}
	v := New()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := v.Validate(&u); err == nil {
			b.Fatal("expected error")
		}
	}
}
