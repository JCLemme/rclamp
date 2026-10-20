package api

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

type sseEvent struct {
	id   uint64
	name string
	data string
}

// sseStream opens an event stream, returning its events as they come and
// the response (for its status and headers).
func sseStream(t *testing.T, ts *httptest.Server, path string, header http.Header) (<-chan sseEvent, *http.Response) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	req, _ := http.NewRequestWithContext(ctx, "GET", ts.URL+path, nil)
	req.Header.Set("Authorization", "Bearer "+testDevToken)
	for k, v := range header {
		req.Header[k] = v
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	out := make(chan sseEvent, 64)
	go func() {
		defer close(out)
		sc := bufio.NewScanner(resp.Body)
		sc.Buffer(make([]byte, 0, 1<<16), 1<<20)
		var ev sseEvent
		for sc.Scan() {
			line := sc.Text()
			switch {
			case line == "":
				if ev.name != "" {
					out <- ev
				}
				ev = sseEvent{}
			case strings.HasPrefix(line, "id: "):
				ev.id, _ = strconv.ParseUint(line[4:], 10, 64)
			case strings.HasPrefix(line, "event: "):
				ev.name = line[7:]
			case strings.HasPrefix(line, "data: "):
				ev.data = line[6:]
			}
		}
	}()
	return out, resp
}

// next waits for the next event named one of names, skipping others.
func next(t *testing.T, events <-chan sseEvent, names ...string) sseEvent {
	t.Helper()
	timeout := time.After(5 * time.Second)
	for {
		select {
		case ev, ok := <-events:
			if !ok {
				t.Fatalf("stream ended waiting for %v", names)
			}
			for _, n := range names {
				if ev.name == n {
					return ev
				}
			}
		case <-timeout:
			t.Fatalf("no %v event within 5s", names)
		}
	}
}

// TestSceneEvents: a snapshot to start, then a shader event when one's
// added (without its script, with its hash) and a removed event when it's
// deleted; resuming from an id carries on from there, and from an id it
// doesn't know starts again from a snapshot.
func TestSceneEvents(t *testing.T) {
	ts, _ := testServer(t)
	events, resp := sseStream(t, ts, "/v1/scene/events", nil)
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("content-type = %q", ct)
	}
	snap := next(t, events, "snapshot")
	var nodes []map[string]any
	if err := json.Unmarshal([]byte(snap.data), &nodes); err != nil || len(nodes) != 1 || nodes[0]["type"] != "roomtone" {
		t.Fatalf("snapshot = %s (%v), want the roomtone alone", snap.data, err)
	}

	code, body := do(t, ts, "POST", "/v1/scene/shader", `{"type":"js","script":"function update(s){return s;}"}`)
	if code != http.StatusCreated {
		t.Fatalf("create = %d %s", code, body)
	}
	var created struct{ ID int64 }
	json.Unmarshal([]byte(body), &created)
	var added sseEvent
	for {
		added = next(t, events, "shader")
		var d map[string]any
		json.Unmarshal([]byte(added.data), &d)
		if int64(d["id"].(float64)) != created.ID {
			continue
		}
		if _, has := d["script"]; has || d["script_hash"] == "" || d["script_hash"] == nil {
			t.Fatalf("shader event = %s, want script_hash and no script", added.data)
		}
		break
	}
	if added.id <= snap.id {
		t.Fatalf("event id %d isn't past the snapshot's %d", added.id, snap.id)
	}

	if code, body := do(t, ts, "DELETE", "/v1/shader/"+itoa(created.ID), ""); code != http.StatusNoContent {
		t.Fatalf("delete = %d %s", code, body)
	}
	removed := next(t, events, "removed")
	if removed.data != `{"id":`+itoa(created.ID)+`}` {
		t.Fatalf("removed = %s", removed.data)
	}

	resumed, _ := sseStream(t, ts, "/v1/scene/events", http.Header{"Last-Event-Id": {strconv.FormatUint(added.id, 10)}})
	if ev := next(t, resumed, "snapshot", "removed"); ev.name != "removed" || ev.id != removed.id {
		t.Fatalf("resuming got %s %d, want the removed event %d", ev.name, ev.id, removed.id)
	}
	fresh, _ := sseStream(t, ts, "/v1/scene/events?last_event_id=999999999", nil)
	next(t, fresh, "snapshot")
}

// TestHealthEvents: the stream starts with the health as it is.
func TestHealthEvents(t *testing.T) {
	ts, _ := testServer(t)
	events, _ := sseStream(t, ts, "/v1/scene/health/events", nil)
	ev := next(t, events, "health")
	var h struct {
		Nodes  []map[string]any `json:"nodes"`
		DryRun *bool            `json:"dry_run"`
	}
	if err := json.Unmarshal([]byte(ev.data), &h); err != nil || len(h.Nodes) != 1 || h.DryRun == nil {
		t.Fatalf("health event = %s (%v)", ev.data, err)
	}
}

// TestShaderLogs: JSON lines (none yet) for a shader, 404 for none, 409 for
// the roomtone; following, the stream ends with removed when it's deleted.
func TestShaderLogs(t *testing.T) {
	ts, _ := testServer(t)
	_, body := do(t, ts, "POST", "/v1/scene/shader", `{"type":"js","script":"function update(s){return s;}"}`)
	var created struct{ ID int64 }
	json.Unmarshal([]byte(body), &created)
	path := "/v1/shader/" + itoa(created.ID) + "/logs"

	if code, body := do(t, ts, "GET", path, ""); code != http.StatusOK || strings.TrimSpace(body) != "[]" {
		t.Fatalf("logs = %d %s, want 200 []", code, body)
	}
	if code, _ := do(t, ts, "GET", "/v1/shader/999/logs", ""); code != http.StatusNotFound {
		t.Fatalf("unknown shader's logs = %d, want 404", code)
	}
	if code, _ := do(t, ts, "GET", "/v1/shader/0/logs", ""); code != http.StatusConflict {
		t.Fatalf("roomtone's logs = %d, want 409", code)
	}

	events, resp := sseStream(t, ts, path+"?follow=1", nil)
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("follow content-type = %q", ct)
	}
	time.Sleep(50 * time.Millisecond) // following before it goes
	do(t, ts, "DELETE", "/v1/shader/"+itoa(created.ID), "")
	if ev := next(t, events, "removed"); ev.data != `{"id":`+itoa(created.ID)+`}` {
		t.Fatalf("removed = %s", ev.data)
	}
}

// TestWSInclude: an include it doesn't know is refused before the upgrade;
// asked for, the touched section follows each frame, one entry a shader.
func TestWSInclude(t *testing.T) {
	ts, _ := testServer(t)
	if code, body := do(t, ts, "GET", "/v1/scene/ws?include=nope", ""); code != http.StatusBadRequest || !strings.Contains(body, "bad_include") {
		t.Fatalf("include=nope = %d %s, want 400 bad_include", code, body)
	}

	// A shader that never answers stalls the frames, unless it's muted
	// (bridged): so muted, it's in every frame's section.
	_, body := do(t, ts, "POST", "/v1/scene/shader", `{"type":"js","script":"function update(s){return s;}"}`)
	var created struct{ ID int64 }
	json.Unmarshal([]byte(body), &created)
	do(t, ts, "POST", "/v1/shader/"+itoa(created.ID)+"/muted", `{"muted":true}`)

	url := "ws" + strings.TrimPrefix(ts.URL, "http") + "/v1/scene/ws?include=frames,touched&access_token=" + testDevToken
	conn, _, err := websocket.DefaultDialer.Dial(url, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, msg, err := conn.ReadMessage()
	if err != nil {
		t.Fatal(err)
	}
	// Two lights (br30: 4 channels, par30: 1), every channel present.
	lights := int(binary.LittleEndian.Uint16(msg[8:]))
	at := 12 + (1+1+4*4) + (1+1+4)
	if lights != 2 || len(msg) < at+4 {
		t.Fatalf("frame = %x: %d lights", msg, lights)
	}
	section := msg[at:]
	count, field := binary.LittleEndian.Uint16(section), binary.LittleEndian.Uint16(section[2:])
	if count != 1 || field != 1 || len(section) != 4+4+1+2 {
		t.Fatalf("touched section = %x, want one shader, 1-byte fields", section)
	}
	if id, flags := binary.LittleEndian.Uint32(section[4:]), section[8]; int64(id) != created.ID || flags != 1 {
		t.Fatalf("shader %d flags %d, want %d muted", id, flags, created.ID)
	}
}
