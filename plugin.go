package main

import (
	"encoding/json"
	"fmt"
	"math"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

const (
	apiBase          = "https://api.listenbrainz.org/1"
	clientName       = "cliamp-listenbrainz"
	pluginVersion    = "1.0.0"
	messageSeconds   = 10
	streamScrobbleAt = 30.0
)

type hostCall func(method string, params, result any) error

type trackEvent struct {
	Title       string  `json:"title"`
	Artist      string  `json:"artist"`
	Album       string  `json:"album"`
	Duration    float64 `json:"duration"`
	Position    float64 `json:"position"`
	PlayedSecs  float64 `json:"played_secs"`
	Stream      bool    `json:"stream"`
	StreamTitle string  `json:"stream_title"`
	Status      string  `json:"status"`
}

type trackInfo struct {
	Artist string
	Title  string
	Album  string
}

type trackMetadata struct {
	ArtistName     string         `json:"artist_name"`
	TrackName      string         `json:"track_name"`
	ReleaseName    string         `json:"release_name,omitempty"`
	AdditionalInfo map[string]any `json:"additional_info"`
}

type listen struct {
	ListenedAt    int64         `json:"listened_at"`
	TrackMetadata trackMetadata `json:"track_metadata"`
}

type nowPlaying struct {
	ID       int64   `json:"id"`
	Key      string  `json:"key"`
	Artist   string  `json:"artist"`
	Title    string  `json:"title"`
	Album    string  `json:"album"`
	Duration float64 `json:"duration"`
}

type streamPlay struct {
	Key      string
	Artist   string
	Title    string
	Album    string
	StartPos float64
	Started  int64
}

type httpReply struct {
	status int
	errMsg string
	body   string
}

func (r httpReply) ok() bool { return r.errMsg == "" && r.status == 200 }

func (r httpReply) label() string {
	if r.errMsg != "" {
		return r.errMsg
	}
	return strconv.Itoa(r.status)
}

type curlCall struct {
	lines []string
	cb    func(httpReply)
}

type plugin struct {
	call hostCall

	token    string
	username string
	mode     string
	inited   bool

	current         trackInfo
	currentDuration float64
	station         trackInfo
	stream          *streamPlay
	session         int

	curls      map[int]*curlCall
	execWarned bool
	flushing   bool
	flushAgain bool
}

func newPlugin(call hostCall) *plugin {
	return &plugin{call: call, mode: "normal", curls: map[int]*curlCall{}}
}

// ---- host helpers ----

func (p *plugin) log(level, message string) {
	_ = p.call("log", map[string]string{"level": level, "message": message}, nil)
}

func (p *plugin) rawMessage(text string) {
	_ = p.call("ui.message", map[string]any{"text": text, "seconds": messageSeconds}, nil)
}

func (p *plugin) message(text string) {
	if p.mode == "off" || p.mode == "silent" {
		return
	}
	p.rawMessage(text)
}

func (p *plugin) nowMs() int64 {
	var ms int64
	_ = p.call("time", nil, &ms)
	return ms
}

func (p *plugin) nowSec() int64 { return p.nowMs() / 1000 }

func (p *plugin) storeGet(key string, out any) bool {
	var raw json.RawMessage
	if err := p.call("store.get", map[string]string{"key": key}, &raw); err != nil {
		return false
	}
	if len(raw) == 0 || string(raw) == "null" {
		return false
	}
	return json.Unmarshal(raw, out) == nil
}

func (p *plugin) storeSet(key string, value any) {
	if err := p.call("store.set", map[string]any{"key": key, "value": value}, nil); err != nil {
		p.log("warn", "store.set "+key+": "+err.Error())
	}
}

func (p *plugin) storeDelete(key string) {
	_ = p.call("store.delete", map[string]string{"key": key}, nil)
}

func (p *plugin) enabled() bool { return p.mode != "off" }
func (p *plugin) ready() bool   { return p.enabled() && p.token != "" }

func (p *plugin) init() {
	p.inited = true
	var cfg map[string]string
	if err := p.call("config", nil, &cfg); err != nil {
		cfg = map[string]string{}
	}
	p.username = strings.TrimSpace(cfg["username"])
	p.token = strings.TrimSpace(cfg["token"])
	if p.token == "" {
		var secret string
		if err := p.call("credentials.get", map[string]string{"key": "token"}, &secret); err == nil {
			p.token = strings.TrimSpace(secret)
		}
	}
	_ = p.call("timer.every", map[string]any{"id": "flush", "seconds": 60}, nil)
	p.nudge(5)
}

func (p *plugin) nudge(seconds float64) {
	_ = p.call("timer.after", map[string]any{"id": "nudge", "seconds": seconds}, nil)
}

func (p *plugin) requestFlush() { p.nudge(0.15) }

// ---- entry point ----

func (p *plugin) handle(method string, raw json.RawMessage) (any, error) {
	if !p.inited && method != "app.quit" {
		p.init()
	}
	switch method {
	case "app.start":
		p.startup()
	case "app.quit":
		p.finishStream(-1)
		p.stream = nil
	case "timer":
		var ev struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(raw, &ev) == nil && (ev.ID == "flush" || ev.ID == "nudge") {
			p.flush()
		}
	case "exec.stdout", "exec.stderr", "exec.exit":
		p.handleExec(method, raw)
	case "track.change":
		p.onTrackChange(raw)
	case "playback.state":
		p.onPlaybackState(raw)
	case "playback.stop":
		p.finishStream(-1)
		p.stream = nil
		p.clearNowPlaying()
	case "track.scrobble":
		p.onTrackScrobble(raw)
	case "key":
		p.onKey(raw)
	case "command.status":
		return p.statusText(), nil
	case "command.test":
		return p.testCommand()
	}
	return nil, nil
}

func (p *plugin) startup() {
	if p.token == "" {
		p.log("warn", "no token configured; add token to [plugins.listenbrainz] in config.toml")
		p.message("[ListenBrainz] Not configured — add your token in [plugins.listenbrainz] or run cliamp setup listenbrainz")
		return
	}
	who := "only"
	if p.username != "" {
		who = "and username"
	}
	p.log("info", "ready (token "+who+" configured)")
}

func (p *plugin) onKey(raw json.RawMessage) {
	var ev struct {
		Key string `json:"key"`
	}
	if json.Unmarshal(raw, &ev) != nil {
		return
	}
	switch ev.Key {
	case "&":
		p.cycleMode()
	case "alt+h":
		p.love()
	case "#":
		p.pin()
	}
}

func (p *plugin) cycleMode() {
	switch p.mode {
	case "normal":
		p.mode = "silent"
		p.rawMessage("ListenBrainz Silence Mode Activated")
	case "silent":
		p.mode = "off"
		p.rawMessage("ListenBrainz Privacy Mode Activated")
	default:
		p.mode = "normal"
		p.rawMessage("ListenBrainz Normal Mode Activated")
	}
}

// ---- playback events ----

func keyFor(artist, title string) string {
	return artist + "|" + title
}

func metaOf(t trackEvent) trackInfo {
	return trackInfo{
		Artist: strings.TrimSpace(t.Artist),
		Title:  strings.TrimSpace(t.Title),
		Album:  strings.TrimSpace(t.Album),
	}
}

func (p *plugin) onTrackChange(raw json.RawMessage) {
	p.finishStream(-1)
	p.stream = nil
	p.storeDelete("scrobbled")
	var t trackEvent
	if json.Unmarshal(raw, &t) != nil {
		return
	}
	p.current = metaOf(t)
	p.currentDuration = t.Duration
	p.station = p.current
}

func (p *plugin) icyMeta(t trackEvent) (string, string) {
	if title := strings.TrimSpace(t.StreamTitle); title != "" {
		if artist, song, ok := strings.Cut(title, " - "); ok {
			artist, song = strings.TrimSpace(artist), strings.TrimSpace(song)
			if artist != "" && song != "" {
				return artist, song
			}
		}
	}
	artist, title := strings.TrimSpace(t.Artist), strings.TrimSpace(t.Title)
	if artist != "" && title != "" && (artist != p.station.Artist || title != p.station.Title) {
		return artist, title
	}
	return "", ""
}

func (p *plugin) onPlaybackState(raw json.RawMessage) {
	var t trackEvent
	if json.Unmarshal(raw, &t) != nil {
		return
	}
	live := t.Stream && t.Duration <= 0
	if live {
		if artist, title := p.icyMeta(t); artist != "" && title != "" {
			key := keyFor(artist, title)
			if p.stream == nil || p.stream.Key != key {
				p.finishStream(t.Position)
				p.stream = &streamPlay{
					Key:      key,
					Artist:   artist,
					Title:    title,
					Album:    strings.TrimSpace(t.Album),
					StartPos: t.Position,
					Started:  p.nowSec(),
				}
			}
			p.current = trackInfo{Artist: artist, Title: title, Album: strings.TrimSpace(t.Album)}
			p.currentDuration = 0
		}
	} else {
		if v := strings.TrimSpace(t.Artist); v != "" {
			p.current.Artist = v
		}
		if v := strings.TrimSpace(t.Title); v != "" {
			p.current.Title = v
		}
		if v := strings.TrimSpace(t.Album); v != "" {
			p.current.Album = v
		}
		if t.Duration > 0 {
			p.currentDuration = t.Duration
		}
	}

	switch t.Status {
	case "playing":
		if p.current.Title != "" {
			p.setNowPlaying()
		}
	case "stopped":
		p.finishStream(t.Position)
		p.stream = nil
		p.clearNowPlaying()
	}
}

func (p *plugin) onTrackScrobble(raw json.RawMessage) {
	var t trackEvent
	if json.Unmarshal(raw, &t) != nil || !p.enabled() || p.token == "" {
		return
	}
	duration := t.Duration
	if t.Stream && duration <= 0 && p.stream != nil {
		return
	}
	artist, title, album := strings.TrimSpace(t.Artist), strings.TrimSpace(t.Title), strings.TrimSpace(t.Album)
	if title == "" {
		artist, title, album = p.current.Artist, p.current.Title, p.current.Album
	}
	if title == "" {
		return
	}
	key := keyFor(artist, title)
	if p.scrobbledFor(key) {
		return
	}
	played := t.PlayedSecs
	threshold := 30.0
	if duration >= 30 {
		threshold = math.Min(duration/2, 240)
	}
	if played < threshold {
		return
	}
	if p.queueScrobble(artist, title, album, duration, played) {
		p.markScrobbled(key)
	}
}

func (p *plugin) scrobbledFor(key string) bool {
	var v string
	return p.storeGet("scrobbled", &v) && v == key
}

func (p *plugin) markScrobbled(key string) { p.storeSet("scrobbled", key) }

func (p *plugin) streamElapsed(position float64) float64 {
	if p.stream == nil {
		return 0
	}
	if position > p.stream.StartPos {
		return position - p.stream.StartPos
	}
	if d := p.nowSec() - p.stream.Started; d > 0 {
		return float64(d)
	}
	return 0
}

func (p *plugin) finishStream(position float64) {
	if p.stream == nil {
		return
	}
	played := p.streamElapsed(position)
	if played < streamScrobbleAt || p.scrobbledFor(p.stream.Key) {
		return
	}
	if p.queueScrobble(p.stream.Artist, p.stream.Title, p.stream.Album, 0, played) {
		p.markScrobbled(p.stream.Key)
	}
}

// ---- submission ----

func buildMetadata(artist, title, album string, duration float64) trackMetadata {
	info := map[string]any{
		"submission_client":         clientName,
		"submission_client_version": pluginVersion,
		"media_player":              "cliamp",
	}
	if duration > 0 {
		info["duration_ms"] = int64(duration * 1000)
	}
	md := trackMetadata{ArtistName: artist, TrackName: title, AdditionalInfo: info}
	if album != "" {
		md.ReleaseName = album
	}
	return md
}

func (p *plugin) queueScrobble(artist, title, album string, duration, played float64) bool {
	if !p.ready() || title == "" {
		return false
	}
	if artist == "" {
		artist = "Unknown Artist"
	}
	played = math.Max(0, played)
	item := listen{
		ListenedAt:    p.nowSec() - int64(played),
		TrackMetadata: buildMetadata(artist, title, album, duration),
	}
	var queue []listen
	p.storeGet("queue", &queue)
	queue = append(queue, item)
	p.storeSet("queue", queue)
	return true
}

func (p *plugin) setNowPlaying() {
	if !p.ready() {
		return
	}
	artist, title, album := p.current.Artist, p.current.Title, p.current.Album
	if artist == "" || title == "" {
		return
	}
	key := keyFor(artist, title)
	var clear bool
	if p.storeGet("clear_now_playing", &clear) && clear {
		p.storeDelete("clear_now_playing")
	} else {
		var last string
		if p.storeGet("last_now_playing_key", &last) && last == key {
			return
		}
	}
	var pending nowPlaying
	havePending := p.storeGet("now_playing", &pending)
	if havePending && pending.Key == key {
		return
	}
	id := p.nowMs()
	if havePending && id <= pending.ID {
		id = pending.ID + 1
	}
	p.storeSet("now_playing", nowPlaying{
		ID:       id,
		Key:      key,
		Artist:   artist,
		Title:    title,
		Album:    album,
		Duration: p.currentDuration,
	})
	p.requestFlush()
}

func (p *plugin) clearNowPlaying() {
	if !p.ready() {
		return
	}
	p.storeDelete("now_playing")
	p.storeSet("clear_now_playing", true)
	p.requestFlush()
}

// ---- async HTTP through curl ----

func (p *plugin) request(method, path string, payload any, cb func(httpReply)) {
	if !p.enabled() {
		cb(httpReply{errMsg: "disabled"})
		return
	}
	args := []string{
		"-sS",
		"--max-time", "15",
		"--max-filesize", "1048576",
		"-w", "\\n__LB_STATUS__%{http_code}",
		"-H", "Authorization: Token " + p.token,
	}
	if method != "GET" {
		body, err := json.Marshal(payload)
		if err != nil {
			cb(httpReply{errMsg: err.Error()})
			return
		}
		args = append(args, "-X", method,
			"-H", "Content-Type: application/json",
			"-d", string(body))
	}
	args = append(args, apiBase+path)

	var res struct {
		ID int `json:"id"`
	}
	err := p.call("exec.run", map[string]any{
		"binary":  "curl",
		"args":    args,
		"timeout": 20,
	}, &res)
	if err != nil {
		if !p.execWarned {
			p.execWarned = true
			p.log("error", "curl unavailable via cliamp.exec ("+err.Error()+"); add 'curl' to [plugins] allowed_binaries in config.toml and restart")
		}
		cb(httpReply{errMsg: "exec unavailable"})
		return
	}
	p.curls[res.ID] = &curlCall{cb: cb}
}

func (p *plugin) get(path string, cb func(httpReply)) {
	p.request("GET", path, nil, cb)
}

func (p *plugin) post(path string, payload any, cb func(httpReply)) {
	p.request("POST", path, payload, cb)
}

var statusMarker = regexp.MustCompile(`\n__LB_STATUS__(\d+)\s*$`)

func (p *plugin) handleExec(method string, raw json.RawMessage) {
	switch method {
	case "exec.stdout":
		var ev struct {
			ID   int    `json:"id"`
			Line string `json:"line"`
		}
		if json.Unmarshal(raw, &ev) == nil {
			if c := p.curls[ev.ID]; c != nil {
				c.lines = append(c.lines, ev.Line)
			}
		}
	case "exec.stderr":
		var ev struct {
			Line string `json:"line"`
		}
		if json.Unmarshal(raw, &ev) == nil && ev.Line != "" {
			p.log("debug", "curl stderr: "+ev.Line)
		}
	case "exec.exit":
		var ev struct {
			ID   int `json:"id"`
			Code int `json:"code"`
		}
		if json.Unmarshal(raw, &ev) != nil {
			return
		}
		call := p.curls[ev.ID]
		if call == nil {
			return
		}
		delete(p.curls, ev.ID)
		if ev.Code != 0 {
			call.cb(httpReply{errMsg: fmt.Sprintf("curl_error_%d", ev.Code)})
			return
		}
		body := strings.Join(call.lines, "\n")
		status := 200
		if m := statusMarker.FindStringSubmatch(body); m != nil {
			body = statusMarker.ReplaceAllString(body, "")
			status, _ = strconv.Atoi(m[1])
		}
		call.cb(httpReply{status: status, body: body})
	}
}

// ---- background worker ----

func (p *plugin) backoffActive() bool {
	var until int64
	return p.storeGet("backoff_until", &until) && p.nowSec() < until
}

func (p *plugin) backoff() {
	var attempts int
	p.storeGet("backoff_attempts", &attempts)
	attempts++
	delay := int64(math.Min(120, 5*math.Pow(2, float64(attempts-1))))
	p.storeSet("backoff_until", p.nowSec()+delay)
	p.storeSet("backoff_attempts", attempts)
}

func (p *plugin) clearBackoff() {
	p.storeDelete("backoff_attempts")
	p.storeDelete("backoff_until")
}

func (p *plugin) flush() {
	if !p.ready() || p.backoffActive() {
		return
	}
	if p.flushing {
		p.flushAgain = true
		return
	}
	p.flushing = true
	p.flushQueue(func() {
		p.flushNowPlaying(func() {
			p.flushing = false
			if p.flushAgain {
				p.flushAgain = false
				p.flush()
			}
		})
	})
}

func (p *plugin) flushQueue(done func()) {
	var queue []listen
	if !p.storeGet("queue", &queue) || len(queue) == 0 {
		done()
		return
	}
	n := len(queue)
	if n > 20 {
		n = 20
	}
	batch := queue[:n]
	listenType := "single"
	if n > 1 {
		listenType = "import"
	}
	p.post("/submit-listens", map[string]any{
		"listen_type": listenType,
		"payload":     batch,
	}, func(r httpReply) {
		switch {
		case r.ok():
			p.clearBackoff()
			rest := append([]listen{}, queue[n:]...)
			p.storeSet("queue", rest)
			if n == 1 {
				md := batch[0].TrackMetadata
				p.session++
				count := p.countListen(md.ArtistName, md.TrackName)
				p.message(fmt.Sprintf("Scrobble Sent: %s - %s [Listen #%s]", md.ArtistName, md.TrackName, formatNumber(int64(count))))
			} else {
				for _, l := range batch {
					p.session++
					p.countListen(l.TrackMetadata.ArtistName, l.TrackMetadata.TrackName)
				}
				p.message(fmt.Sprintf("%d scrobbles sent to ListenBrainz", n))
			}
			p.fetchStats()
		case r.errMsg == "" && r.status == 429:
			p.backoff()
			p.log("warn", "ListenBrainz rate limited (429); backing off")
		case r.errMsg == "" && r.status == 401:
			p.log("error", "ListenBrainz rejected the token (401). Check token in [plugins.listenbrainz]")
		default:
			p.backoff()
			p.log("warn", "ListenBrainz submit failed: status="+r.label())
		}
		done()
	})
}

func (p *plugin) flushNowPlaying(done func()) {
	var clear bool
	if p.storeGet("clear_now_playing", &clear) && clear {
		var last string
		if !p.storeGet("last_now_playing_key", &last) || last == "" {
			p.storeDelete("clear_now_playing")
			p.sendNowPlaying(done)
			return
		}
		p.post("/playing-now/delete", map[string]string{"client": clientName}, func(r httpReply) {
			if r.ok() || (r.errMsg == "" && r.status == 404) {
				p.storeDelete("clear_now_playing")
				p.storeDelete("last_now_playing_key")
				p.storeDelete("msid")
			} else {
				p.backoff()
				p.log("warn", "playing-now/delete failed (status="+r.label()+"); backing off")
			}
			p.sendNowPlaying(done)
		})
		return
	}
	p.sendNowPlaying(done)
}

func (p *plugin) sendNowPlaying(done func()) {
	var pending nowPlaying
	if !p.storeGet("now_playing", &pending) {
		done()
		return
	}
	var last string
	if p.storeGet("last_now_playing_key", &last) && pending.Key == last {
		p.storeDelete("now_playing")
		done()
		return
	}
	p.post("/submit-listens?return_msid=true", map[string]any{
		"listen_type": "playing_now",
		"payload": []any{
			map[string]any{
				"track_metadata": buildMetadata(pending.Artist, pending.Title, pending.Album, pending.Duration),
			},
		},
	}, func(r httpReply) {
		if r.ok() {
			var data struct {
				RecordingMsid string `json:"recording_msid"`
			}
			if decode(r.body, &data) && data.RecordingMsid != "" {
				p.storeSet("msid", map[string]string{"key": pending.Key, "msid": data.RecordingMsid})
			}
			p.storeSet("last_now_playing_key", pending.Key)
			var current nowPlaying
			if p.storeGet("now_playing", &current) && current.ID == pending.ID {
				p.storeDelete("now_playing")
			}
		} else {
			if r.errMsg == "" && r.status == 401 {
				p.log("error", "ListenBrainz rejected the token (401). Check token in [plugins.listenbrainz]")
			} else {
				p.backoff()
				p.log("debug", "playing_now submission failed: status="+r.label())
			}
		}
		done()
	})
}

func (p *plugin) fetchStats() {
	if p.username == "" {
		return
	}
	p.get("/user/"+url.QueryEscape(p.username)+"/listen-count", func(r httpReply) {
		total := "?"
		if r.ok() {
			var data struct {
				Payload struct {
					Count int64 `json:"count"`
				} `json:"payload"`
			}
			if decode(r.body, &data) && data.Payload.Count > 0 {
				total = formatNumber(data.Payload.Count)
			}
		}
		p.message("[Total: " + total + " | Session: " + formatNumber(int64(p.session)) + "]")
	})
}

func (p *plugin) countListen(artist, title string) int {
	counts := map[string]int{}
	p.storeGet("counts", &counts)
	key := keyFor(artist, title)
	counts[key]++
	p.storeSet("counts", counts)
	return counts[key]
}

func decode(body string, out any) bool {
	if body == "" {
		return false
	}
	return json.Unmarshal([]byte(body), out) == nil
}

func formatNumber(n int64) string {
	s := strconv.FormatInt(n, 10)
	neg := strings.HasPrefix(s, "-")
	if neg {
		s = s[1:]
	}
	var b strings.Builder
	for i, r := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(r)
	}
	if neg {
		return "-" + b.String()
	}
	return b.String()
}

// ---- love / pin ----

func (p *plugin) meta() (string, string, string) {
	if p.current.Title == "" || p.current.Artist == "" {
		var t trackEvent
		if p.call("track.get", nil, &t) == nil {
			if p.current.Artist == "" {
				p.current.Artist = strings.TrimSpace(t.Artist)
			}
			if p.current.Title == "" {
				p.current.Title = strings.TrimSpace(t.Title)
			}
			if p.current.Album == "" {
				p.current.Album = strings.TrimSpace(t.Album)
			}
		}
	}
	return p.current.Artist, p.current.Title, p.current.Album
}

func (p *plugin) resolveID(cb func(kind, id string)) {
	artist, title, _ := p.meta()
	var cached struct {
		Key  string `json:"key"`
		Msid string `json:"msid"`
	}
	if p.storeGet("msid", &cached) && cached.Msid != "" && cached.Key == keyFor(artist, title) {
		cb("recording_msid", cached.Msid)
		return
	}
	if title == "" {
		cb("", "")
		return
	}
	p.get("/metadata/lookup/?recording_name="+url.QueryEscape(title)+
		"&artist_name="+url.QueryEscape(artist), func(r httpReply) {
		if r.ok() {
			var data struct {
				RecordingMbid string `json:"recording_mbid"`
				RecordingMsid string `json:"recording_msid"`
			}
			if decode(r.body, &data) {
				if data.RecordingMbid != "" {
					cb("recording_mbid", data.RecordingMbid)
					return
				}
				if data.RecordingMsid != "" {
					cb("recording_msid", data.RecordingMsid)
					return
				}
			}
		}
		cb("", "")
	})
}

func (p *plugin) feedbackScore(kind, id string, cb func(score *int)) {
	if p.username == "" {
		cb(nil)
		return
	}
	param := "recording_msids"
	if kind == "recording_mbid" {
		param = "recording_mbids"
	}
	p.get("/feedback/user/"+url.QueryEscape(p.username)+
		"/get-feedback-for-recordings?"+param+"="+url.QueryEscape(id), func(r httpReply) {
		if r.ok() {
			var data struct {
				Feedback []struct {
					RecordingMbid string `json:"recording_mbid"`
					RecordingMsid string `json:"recording_msid"`
					Score         int    `json:"score"`
				} `json:"feedback"`
			}
			if decode(r.body, &data) {
				for _, item := range data.Feedback {
					match := item.RecordingMbid == id
					if kind != "recording_mbid" {
						match = item.RecordingMsid == id
					}
					if match {
						score := item.Score
						cb(&score)
						return
					}
				}
			}
		}
		cb(nil)
	})
}

func (p *plugin) setLoved(id string, loved bool) {
	all := map[string]bool{}
	p.storeGet("loved", &all)
	all[id] = loved
	p.storeSet("loved", all)
}

func (p *plugin) love() {
	if !p.enabled() {
		return
	}
	if p.token == "" {
		p.message("[ListenBrainz] Not configured — add token in [plugins.listenbrainz]")
		return
	}
	artist, title, _ := p.meta()
	if title == "" {
		p.message("[ListenBrainz] No track playing")
		return
	}
	p.resolveID(func(kind, id string) {
		if id == "" {
			p.message("[ListenBrainz] Couldn't identify this recording (no MBID match)")
			return
		}
		p.feedbackScore(kind, id, func(score *int) {
			loved := false
			if score != nil {
				loved = *score == 1
			} else {
				all := map[string]bool{}
				p.storeGet("loved", &all)
				loved = all[id]
			}
			newScore := 1
			if loved {
				newScore = 0
			}
			body := map[string]any{"score": newScore}
			body[kind] = id
			p.post("/feedback/recording-feedback", body, func(r httpReply) {
				if !r.ok() {
					p.log("warn", "ListenBrainz feedback submission failed")
					p.message("[ListenBrainz] Unable to update love status now")
					return
				}
				if newScore == 1 {
					p.message("♥ Loved: " + artist + " - " + title)
				} else {
					p.message("♡ Unloved: " + artist + " - " + title)
				}
				p.setLoved(id, newScore == 1)
			})
		})
	})
}

func (p *plugin) pin() {
	if !p.enabled() {
		return
	}
	if p.token == "" {
		p.message("[ListenBrainz] Not configured — add token in [plugins.listenbrainz]")
		return
	}
	if p.username == "" {
		p.message("[ListenBrainz] Set username in [plugins.listenbrainz] to pin tracks")
		return
	}
	artist, title, _ := p.meta()
	if title == "" {
		p.message("[ListenBrainz] No track playing")
		return
	}
	p.resolveID(func(kind, id string) {
		if id == "" {
			p.message("[ListenBrainz] Couldn't identify this recording (no MBID match)")
			return
		}
		p.get("/user/"+url.QueryEscape(p.username)+"/pins/current", func(r httpReply) {
			var pinnedMsid, pinnedMbid string
			if r.ok() {
				var data struct {
					PinnedRecording struct {
						RecordingMsid string `json:"recording_msid"`
						RecordingMbid string `json:"recording_mbid"`
					} `json:"pinned_recording"`
				}
				if decode(r.body, &data) {
					pinnedMsid = data.PinnedRecording.RecordingMsid
					pinnedMbid = data.PinnedRecording.RecordingMbid
				}
			}
			isPinned := pinnedMsid == id
			if kind == "recording_mbid" {
				isPinned = pinnedMbid == id
			}
			path := "/pin"
			body := map[string]any{kind: id}
			if isPinned {
				path = "/unpin"
				body = map[string]any{}
			}
			p.post(path, body, func(pr httpReply) {
				if !pr.ok() {
					p.log("warn", "ListenBrainz pin failed: status="+pr.label())
					p.message("[ListenBrainz] Unable to update pin now")
					return
				}
				if isPinned {
					p.message("Unpinned: " + artist + " - " + title)
				} else {
					p.message("📌 Pinned: " + artist + " - " + title)
				}
			})
		})
	})
}

// ---- commands ----

func (p *plugin) statusText() string {
	tokenState := "MISSING"
	if p.token != "" {
		tokenState = "configured"
	}
	var queue []listen
	p.storeGet("queue", &queue)
	username := p.username
	if username == "" {
		username = "(not set)"
	}
	lines := []string{
		"ListenBrainz plugin " + pluginVersion,
		"mode: " + p.mode,
		"token: " + tokenState,
		"username: " + username,
		"session scrobbles: " + strconv.Itoa(p.session),
		"queued: " + strconv.Itoa(len(queue)),
	}
	var pending nowPlaying
	if p.storeGet("now_playing", &pending) {
		lines = append(lines, "now playing pending: "+pending.Artist+" - "+pending.Title)
	}
	if p.backoffActive() {
		var until int64
		p.storeGet("backoff_until", &until)
		lines = append(lines, "backoff until: "+strconv.FormatInt(until, 10))
	}
	if artist, title, _ := p.meta(); title != "" {
		lines = append(lines, "current: "+artist+" - "+title)
	}
	return strings.Join(lines, "\n")
}

func (p *plugin) testCommand() (string, error) {
	if p.token == "" {
		return "no token configured — add token to [plugins.listenbrainz]", nil
	}
	artist, title, _ := p.meta()
	if title == "" {
		return "no track playing — nothing to test", nil
	}
	payload := map[string]any{
		"listen_type": "playing_now",
		"payload": []any{
			map[string]any{"track_metadata": buildMetadata(artist, title, "", 0)},
		},
	}
	var resp struct {
		Status int    `json:"status"`
		Body   string `json:"body"`
	}
	err := p.call("http.post", map[string]any{
		"url": apiBase + "/submit-listens?return_msid=true",
		"headers": map[string]string{
			"Content-Type":  "application/json",
			"Authorization": "Token " + p.token,
		},
		"json": payload,
	}, &resp)
	if err != nil {
		return "FAILED: " + err.Error() + " — check network, then check ~/.config/cliamp/plugins.log", nil
	}
	if resp.Status == 200 {
		return "OK: playing_now accepted by ListenBrainz (token valid)", nil
	}
	return "FAILED: status=" + strconv.Itoa(resp.Status) +
		" — check token and network, then check ~/.config/cliamp/plugins.log", nil
}
