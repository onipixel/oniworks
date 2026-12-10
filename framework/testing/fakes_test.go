package testing

import (
	"context"
	"encoding/json"
	"io"
	"strings"
	stdtesting "testing"
	"time"

	"github.com/onipixel/oniworks/framework/mail"
	"github.com/onipixel/oniworks/framework/queue"
	"github.com/onipixel/oniworks/framework/storage"
)

type fakeTestJob struct{ ID int }

func (fakeTestJob) Handle(context.Context) error { return nil }

func TestFakeQueueAsDriver(t *stdtesting.T) {
	fq := &FakeQueue{}
	m := queue.NewManager(fq, queue.Options{})
	if err := m.Dispatch(context.Background(), "emails", fakeTestJob{ID: 7}, time.Minute); err != nil {
		t.Fatal(err)
	}
	fq.AssertDispatched(t, "fakeTestJob")
	fq.AssertNotDispatched(t, "Other")
	j := fq.Jobs[0]
	if j.Queue != "emails" || j.Delay <= 0 || j.Delay > time.Minute || !strings.Contains(string(j.Payload.(json.RawMessage)), `"ID":7`) {
		t.Errorf("unexpected recorded job: %+v", j)
	}
	if p, err := fq.Pop(context.Background(), "emails"); p != nil || err != nil {
		t.Errorf("Pop = %v, %v; want nil, nil", p, err)
	}
}

func TestFakeStorageAsDisk(t *stdtesting.T) {
	fs := NewFakeStorage()
	var d storage.Disk = fs
	ctx := context.Background()

	if err := d.Put(ctx, "avatars/1.jpg", strings.NewReader("img")); err != nil {
		t.Fatal(err)
	}
	fs.AssertStored(t, "avatars/1.jpg")
	if err := d.Copy(ctx, "avatars/1.jpg", "avatars/2.jpg"); err != nil {
		t.Fatal(err)
	}
	if err := d.Move(ctx, "avatars/2.jpg", "avatars/3.jpg"); err != nil {
		t.Fatal(err)
	}
	fs.AssertNotStored(t, "avatars/2.jpg")
	if keys, _ := d.List(ctx, "avatars/"); strings.Join(keys, ",") != "avatars/1.jpg,avatars/3.jpg" {
		t.Errorf("List = %v", keys)
	}
	rc, err := d.Get(ctx, "avatars/3.jpg")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(rc)
	if string(b) != "img" {
		t.Errorf("Get = %q", b)
	}
	if n, _ := d.Size(ctx, "avatars/3.jpg"); n != 3 {
		t.Errorf("Size = %d", n)
	}
	if _, err := d.Get(ctx, "missing"); err == nil {
		t.Error("Get(missing) should fail")
	}
	if err := d.Delete(ctx, "avatars/1.jpg"); err != nil {
		t.Fatal(err)
	}
	if ok, _ := d.Exists(ctx, "avatars/1.jpg"); ok {
		t.Error("deleted object still exists")
	}
}

func TestFakeMailAsTransport(t *stdtesting.T) {
	fake := &FakeMail{}
	m := mail.New(mail.Config{FromAddr: "app@example.com"}).WithTransport(fake)
	if err := m.NewMessage(context.Background()).To("alice@example.com").Subject("Hi").Text("body").Send(); err != nil {
		t.Fatal(err)
	}
	fake.AssertSent(t, "alice@example.com")
	if msg, _ := fake.Last(); msg.Subject != "Hi" || msg.Text != "body" {
		t.Fatalf("recorded %+v", msg)
	}
}
