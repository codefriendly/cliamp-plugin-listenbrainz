package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
)

type execCall struct {
	id   int
	args []string
}

type fakeHost struct {
	cfg     map[string]string
	secrets map[string]string
	store   map[string]json.RawMessage
	now     int64
	execs   []execCall
	nextID  int
	logs    []string
	msgs    []string
	httpRes map[string]any
}

func newFake() *fakeHost {
	return &fakeHost{
		cfg:     map[string]string{},
		secrets: map[string]string{},
		store:   map[string]json.RawMessage{},
		now:     1_000_000,
	}
}

func setResult(result any, v any) error {
	if result == nil {
		return nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, result)
}

func (f *fakeHost) call(method string, params, result any) error {
	data, _ := json.Marshal(params)
	var m map[string]any
	_ = json.Unmarshal(data, &m)
	str := func(key string) string {
		v, _ := m[key].(string)
		return v
	}
	switch method {
	case "config":
		return setResult(result, f.cfg)
	case "credentials.get":
		return setResult(result, f.secrets[str("key")])
	case "store.get":
		raw, ok := f.store[str("key")]
		if !ok {
			raw = json.RawMessage("null")
		}
		if r, ok := result.(*json.RawMessage); ok {
			*r = raw
			return nil
		}
		return json.Unmarshal(raw, result)
	case "store.set":
		b, err := json.Marshal(m["value"])
		if err != nil {
			return err
		}
		f.store[str("key")] = b
		return nil
	case "store.delete":
		delete(f.store, str("key"))
		return nil
	case "time":
		return setResult(result, f.now)
	case "timer.every", "timer.after", "timer.cancel":
		return nil
	case "log":
		f.logs = append(f.logs, str("message"))
		return nil
	case "ui.message":
		f.msgs = append(f.msgs, str("text"))
		return nil
	case "track.get":
		return nil
	case "exec.run":
		f.nextID++
		var args []string
		if list, ok := m["args"].([]any); ok {
			for _, a := range list {
				args = append(args, fmt.Sprint(a))
			}
		}
		f.execs = append(f.execs, execCall{id: f.nextID, args: args})
		return setResult(result, map[string]any{"id": f.nextID})
	case "http.post":
		return setResult(result, f.httpRes)
	default:
		return errors.New("unhandled host call " + method)
	}
}

func (f *fakeHost) lastExec() execCall {
	return f.execs[len(f.execs)-1]
}

func (f *fakeHost) reply(p *plugin, call execCall, status int, body string) {
	lines := strings.Split(body, "\n")
	lines = append(lines, fmt.Sprintf("__LB_STATUS__%d", status))
	for _, line := range lines {
		raw, _ := json.Marshal(map[string]any{"id": call.id, "line": line})
		_, _ = p.handle("exec.stdout", raw)
	}
	exit, _ := json.Marshal(map[string]any{"id": call.id, "code": 0})
	_, _ = p.handle("exec.exit", exit)
}

func argValue(args []string, flag string) string {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == flag {
			return args[i+1]
		}
	}
	return ""
}

func startPlugin(t *testing.T) (*fakeHost, *plugin) {
	t.Helper()
	f := newFake()
	f.cfg["token"] = "tok"
	p := newPlugin(f.call)
	if _, err := p.handle("app.start", nil); err != nil {
		t.Fatal(err)
	}
	return f, p
}

func sendEvent(t *testing.T, p *plugin, method string, payload any) {
	t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.handle(method, raw); err != nil {
		t.Fatal(err)
	}
}

func readStore[T any](t *testing.T, f *fakeHost, key string) T {
	t.Helper()
	var out T
	raw, ok := f.store[key]
	if !ok {
		return out
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestScrobbleQueuesAndSends(t *testing.T) {
	f, p := startPlugin(t)
	sendEvent(t, p, "track.change", map[string]any{
		"title": "Song", "artist": "Band", "album": "Album", "duration": 200,
	})
	sendEvent(t, p, "track.scrobble", map[string]any{
		"title": "Song", "artist": "Band", "album": "Album", "duration": 200, "played_secs": 120,
	})
	queue := readStore[[]listen](t, f, "queue")
	if len(queue) != 1 {
		t.Fatalf("queue length = %d, want 1", len(queue))
	}
	got := queue[0]
	if got.ListenedAt != 880 {
		t.Fatalf("listened_at = %d, want 880", got.ListenedAt)
	}
	if got.TrackMetadata.ArtistName != "Band" || got.TrackMetadata.TrackName != "Song" ||
		got.TrackMetadata.ReleaseName != "Album" {
		t.Fatalf("bad metadata: %+v", got.TrackMetadata)
	}
	if got.TrackMetadata.AdditionalInfo["duration_ms"] != float64(200000) {
		t.Fatalf("duration_ms = %v", got.TrackMetadata.AdditionalInfo["duration_ms"])
	}

	if len(f.execs) != 0 {
		t.Fatalf("scrobble event did HTTP directly: %d execs", len(f.execs))
	}
	if _, err := p.handle("timer", json.RawMessage(`{"id":"nudge"}`)); err != nil {
		t.Fatal(err)
	}
	if len(f.execs) != 1 {
		t.Fatalf("execs = %d, want 1", len(f.execs))
	}
	call := f.lastExec()
	if url := call.args[len(call.args)-1]; !strings.HasSuffix(url, "/submit-listens") {
		t.Fatalf("url = %s", url)
	}
	var body struct {
		ListenType string   `json:"listen_type"`
		Payload    []listen `json:"payload"`
	}
	if err := json.Unmarshal([]byte(argValue(call.args, "-d")), &body); err != nil {
		t.Fatal(err)
	}
	if body.ListenType != "single" || len(body.Payload) != 1 {
		t.Fatalf("bad submit body: %s", argValue(call.args, "-d"))
	}

	f.reply(p, call, 200, `{}`)
	if q := readStore[[]listen](t, f, "queue"); len(q) != 0 {
		t.Fatalf("queue not cleared: %d", len(q))
	}
	counts := readStore[map[string]int](t, f, "counts")
	if counts["Band|Song"] != 1 {
		t.Fatalf("counts = %v", counts)
	}
	if len(f.msgs) == 0 || !strings.Contains(f.msgs[len(f.msgs)-1], "Scrobble Sent") {
		t.Fatalf("messages = %v", f.msgs)
	}
}

func TestQueueFailureKeepsItemsAndBacksOff(t *testing.T) {
	f, p := startPlugin(t)
	sendEvent(t, p, "track.scrobble", map[string]any{
		"title": "Song", "artist": "Band", "duration": 200, "played_secs": 120,
	})
	_, _ = p.handle("timer", json.RawMessage(`{"id":"nudge"}`))
	call := f.lastExec()
	f.reply(p, call, 500, `{"error":"nope"}`)
	if q := readStore[[]listen](t, f, "queue"); len(q) != 1 {
		t.Fatalf("queue length = %d, want 1", len(q))
	}
	if !p.backoffActive() {
		t.Fatal("expected backoff after failure")
	}
	p.flush()
	if len(f.execs) != 1 {
		t.Fatalf("flushed during backoff: %d execs", len(f.execs))
	}
}

func TestBatchUsesImport(t *testing.T) {
	f, p := startPlugin(t)
	for i := 0; i < 2; i++ {
		p.queueScrobble("Band", fmt.Sprintf("Song %d", i), "", 120, 60)
	}
	_, _ = p.handle("timer", json.RawMessage(`{"id":"nudge"}`))
	call := f.lastExec()
	var body struct {
		ListenType string `json:"listen_type"`
	}
	if err := json.Unmarshal([]byte(argValue(call.args, "-d")), &body); err != nil {
		t.Fatal(err)
	}
	if body.ListenType != "import" {
		t.Fatalf("listen_type = %q, want import", body.ListenType)
	}
}

func TestNowPlayingAndClear(t *testing.T) {
	f, p := startPlugin(t)
	sendEvent(t, p, "track.change", map[string]any{
		"title": "Song", "artist": "Band", "duration": 200,
	})
	sendEvent(t, p, "playback.state", map[string]any{
		"title": "Song", "artist": "Band", "duration": 200, "position": 1, "status": "playing",
	})
	if _, err := p.handle("timer", json.RawMessage(`{"id":"nudge"}`)); err != nil {
		t.Fatal(err)
	}
	if len(f.execs) == 0 {
		t.Fatal("no request after now playing")
	}
	call := f.lastExec()
	if body := argValue(call.args, "-d"); !strings.Contains(body, `"playing_now"`) {
		t.Fatalf("expected playing_now submission, got %s", body)
	}
	f.reply(p, call, 200, `{"recording_msid":"rec-1"}`)
	cached := readStore[map[string]string](t, f, "msid")
	if cached["msid"] != "rec-1" {
		t.Fatalf("msid cache = %v", cached)
	}

	// Stop queues a clear; the next flush should call playing-now/delete.
	sendEvent(t, p, "playback.stop", map[string]any{})
	if _, err := p.handle("timer", json.RawMessage(`{"id":"nudge"}`)); err != nil {
		t.Fatal(err)
	}
	call = f.lastExec()
	if url := call.args[len(call.args)-1]; !strings.HasSuffix(url, "/playing-now/delete") {
		t.Fatalf("expected playing-now/delete, got %s", url)
	}
	f.reply(p, call, 200, `{}`)
	var clear bool
	if p.storeGet("clear_now_playing", &clear) && clear {
		t.Fatal("clear flag not removed")
	}
}

func TestLiveStreamRotation(t *testing.T) {
	f, p := startPlugin(t)
	sendEvent(t, p, "track.change", map[string]any{
		"title": "Station", "artist": "Radio", "stream": true, "duration": 0,
	})
	sendEvent(t, p, "playback.state", map[string]any{
		"title": "Station", "artist": "Radio", "stream": true, "duration": 0,
		"stream_title": "Artist One - Song One", "position": 0, "status": "playing",
	})
	sendEvent(t, p, "playback.state", map[string]any{
		"title": "Station", "artist": "Radio", "stream": true, "duration": 0,
		"stream_title": "Artist Two - Song Two", "position": 31, "status": "playing",
	})
	queue := readStore[[]listen](t, f, "queue")
	if len(queue) != 1 {
		t.Fatalf("queue length = %d, want 1", len(queue))
	}
	md := queue[0].TrackMetadata
	if md.ArtistName != "Artist One" || md.TrackName != "Song One" {
		t.Fatalf("scrobbled %q - %q", md.ArtistName, md.TrackName)
	}
	if len(f.execs) != 0 {
		t.Fatal("stream scrobble hit network in event hook")
	}
}

func TestModeOffStopsScrobbling(t *testing.T) {
	f, p := startPlugin(t)
	for i := 0; i < 2; i++ {
		sendEvent(t, p, "key", map[string]any{"key": "&"})
	}
	sendEvent(t, p, "track.scrobble", map[string]any{
		"title": "Song", "artist": "Band", "duration": 200, "played_secs": 150,
	})
	if q := readStore[[]listen](t, f, "queue"); len(q) != 0 {
		t.Fatalf("mode off still queued %d listens", len(q))
	}
}

func TestLoveUsesCachedMsid(t *testing.T) {
	f, p := startPlugin(t)
	f.store["msid"], _ = json.Marshal(map[string]string{"key": "Band|Song", "msid": "rec-1"})
	sendEvent(t, p, "track.change", map[string]any{"title": "Song", "artist": "Band"})
	sendEvent(t, p, "key", map[string]any{"key": "alt+h"})
	if len(f.execs) != 1 {
		t.Fatalf("execs = %d, want 1", len(f.execs))
	}
	call := f.lastExec()
	if url := call.args[len(call.args)-1]; !strings.HasSuffix(url, "/feedback/recording-feedback") {
		t.Fatalf("url = %s", url)
	}
	if body := argValue(call.args, "-d"); !strings.Contains(body, `"recording_msid":"rec-1"`) || !strings.Contains(body, `"score":1`) {
		t.Fatalf("feedback body = %s", body)
	}
}
