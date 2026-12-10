package main

import (
	"testing"
	"time"
)

func TestStubOutputPathNoDoubleSuffix(t *testing.T) {
	for _, c := range []struct{ kind, name, want string }{
		{"controller", "User", "user_controller.go"},
		{"controller", "UserController", "user_controller.go"},
		{"seeder", "UserSeeder", "user_seeder.go"},
		{"test", "PostTest", "post_test.go"},
		{"job", "SendEmail", "send_email_job.go"},
	} {
		if _, got := stubOutputPathAt(c.kind, c.name, time.Time{}); got != c.want {
			t.Errorf("%s %s: got %s, want %s", c.kind, c.name, got, c.want)
		}
	}
}
