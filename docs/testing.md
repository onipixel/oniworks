# Testing

OniWorks ships with a fluent HTTP test client and fake drivers for mail, queues, and storage.

## HTTP Tests

```go
import (
    "testing"
    onitest "github.com/onipixel/oniworks/framework/testing"
)

func TestCreatePost(t *testing.T) {
    app := onitest.NewApp(t, myRouter)

    resp := app.WithBearerToken("test-token").POST("/api/v1/posts", map[string]any{
        "title":   "Hello OniWorks",
        "content": "This is a test post.",
    }).Send()

    resp.AssertCreated().
        AssertJSON("message", "created").
        AssertHeader("Content-Type", "application/json")
}

func TestGetPost(t *testing.T) {
    app := onitest.NewApp(t, myRouter)

    resp := app.GET("/api/v1/posts/1").Send()
    resp.AssertOK()

    var post map[string]any
    resp.JSON(&post)
    // assert post fields...
}

func TestUnauthorized(t *testing.T) {
    app := onitest.NewApp(t, myRouter)
    app.GET("/api/v1/posts").Send().AssertUnauthorized()
}
```

## Fake Mail

`FakeMail` is a `mail.Transport`. Swap it into your mailer and every message
is recorded instead of sent:

```go
func TestWelcomeEmail(t *testing.T) {
    fake := &onitest.FakeMail{}
    mailer := mail.New(mail.Config{FromAddr: "app@example.com"}).WithTransport(fake)

    svc := NewUserService(mailer)
    svc.Register("alice@example.com", "password123")

    fake.AssertSent(t, "alice@example.com")

    msg, ok := fake.Last()
    if !ok || msg.Subject != "Welcome to OniWorks!" {
        t.Error("unexpected email")
    }
}
```

## Fake Queue

`FakeQueue` is a `queue.Driver` that records dispatched jobs and never runs them:

```go
func TestJobDispatched(t *testing.T) {
    fq := &onitest.FakeQueue{}
    svc := NewOrderService(queue.NewManager(fq, queue.Options{}))
    svc.PlaceOrder(order)

    fq.AssertDispatched(t, "ProcessOrderJob")
    fq.AssertNotDispatched(t, "CancelOrderJob")
}
```

## Fake Storage

`FakeStorage` is an in-memory `storage.Disk`:

```go
func TestAvatarUpload(t *testing.T) {
    fs := onitest.NewFakeStorage()
    svc := NewProfileService(fs)
    svc.UploadAvatar(1, bytes.NewReader(imageData))

    fs.AssertStored(t, "avatars/1.jpg")
    if data, _ := fs.Contents("avatars/1.jpg"); len(data) == 0 {
        t.Error("empty avatar")
    }
}
```

## Test Assertions

| Method | Description |
|--------|-------------|
| `resp.AssertStatus(code)` | Assert HTTP status code |
| `resp.AssertOK()` | Assert 200 |
| `resp.AssertCreated()` | Assert 201 |
| `resp.AssertNotFound()` | Assert 404 |
| `resp.AssertUnauthorized()` | Assert 401 |
| `resp.AssertJSON(key, val)` | Assert JSON field value |
| `resp.AssertContains(str)` | Assert body contains string |
| `resp.AssertHeader(key, val)` | Assert response header |
| `resp.JSON(&v)` | Decode body into v |
| `resp.BodyString()` | Get body as string |

## Running Tests

```bash
go test ./...                    # all tests
go test ./tests/... -v           # verbose
go test ./tests/... -run TestAPI # specific test
```
