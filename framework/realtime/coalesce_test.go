package realtime

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// TestAppendTextFrameHeaders: the three length encodings of a server text frame.
func TestAppendTextFrameHeaders(t *testing.T) {
	for _, tc := range []struct {
		n      int
		header []byte
	}{
		{0, []byte{0x81, 0}},
		{125, []byte{0x81, 125}},
		{126, []byte{0x81, 126, 0, 126}},
		{65535, []byte{0x81, 126, 0xFF, 0xFF}},
		{65536, []byte{0x81, 127, 0, 0, 0, 0, 0, 1, 0, 0}},
	} {
		payload := bytes.Repeat([]byte{'x'}, tc.n)
		got := appendTextFrame([]byte("prev"), payload)
		if !bytes.HasPrefix(got, []byte("prev")) {
			t.Fatalf("len %d: existing bytes overwritten", tc.n)
		}
		got = got[4:]
		if !bytes.Equal(got[:len(tc.header)], tc.header) || !bytes.Equal(got[len(tc.header):], payload) {
			t.Errorf("len %d: header % x, want % x (frame length %d)", tc.n, got[:min(len(got), 10)], tc.header, len(got))
		}
	}
}

// TestWriteLoopCoalescedFramesArriveIntact: a burst queued faster than the
// connection is written goes out as joined frames. A real client must still
// read every event, whole and in order, across all three frame-length
// encodings (including a frame larger than the coalescing limit queued behind
// small ones).
func TestWriteLoopCoalescedFramesArriveIntact(t *testing.T) {
	sizes := []int{1, 80, 125, 126, 300, 5000, 70000, 2, 40000, 9}
	const rounds = 20 // 200 events: under the 256-frame send buffer
	hub := New(Options{CheckOrigin: func(*http.Request) bool { return true }})
	defer hub.Shutdown()
	hub.Channel("burst", func(c *Conn, e *Event) error {
		if e.Type == EventTypeSubscribe {
			return nil
		}
		for i := 0; i < rounds*len(sizes); i++ {
			body, _ := json.Marshal(map[string]any{"i": i, "pad": strings.Repeat("p", sizes[i%len(sizes)])})
			if !c.Send(&Event{Type: "item", Channel: "burst", Payload: body}) {
				t.Errorf("send %d refused", i)
			}
		}
		return nil
	})
	srv := httptest.NewServer(hub)
	defer srv.Close()
	ws, _, err := websocket.DefaultDialer.Dial("ws"+srv.URL[4:], nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ws.Close()
	if err := ws.WriteMessage(websocket.TextMessage, []byte(`{"type":"go","channel":"burst"}`)); err != nil {
		t.Fatal(err)
	}
	_ = ws.SetReadDeadline(time.Now().Add(10 * time.Second))
	for want := 0; want < rounds*len(sizes); {
		_, msg, err := ws.ReadMessage()
		if err != nil {
			t.Fatalf("after %d events: %v", want, err)
		}
		var e Event
		if err := json.Unmarshal(msg, &e); err != nil {
			t.Fatalf("event %d is not valid JSON (%d bytes): %v", want, len(msg), err)
		}
		if e.Type != "item" {
			continue // the connect event
		}
		var body struct {
			I   int    `json:"i"`
			Pad string `json:"pad"`
		}
		if err := json.Unmarshal(e.Payload, &body); err != nil {
			t.Fatal(err)
		}
		if body.I != want || len(body.Pad) != sizes[want%len(sizes)] {
			t.Fatalf("got event %d with %d bytes of padding, want event %d with %d", body.I, len(body.Pad), want, sizes[want%len(sizes)])
		}
		want++
	}
}
