package main

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	cliamp "example.org/guest/sdk"
)

const (
	pluginVersion = "1.0.0"
	userAgent     = "cliamp-gpodder-sync/" + pluginVersion
	storeLimit    = 1000
	queueLimit    = 500
	resumeMinPos  = 15.0
	resumeMaxFrac = 0.9
	seekTol       = 2.0
	seekRetries   = 4
	seekDelay     = 1.0
)

type action struct {
	Podcast   string  `json:"podcast"`
	Episode   string  `json:"episode"`
	Device    string  `json:"device"`
	Action    string  `json:"action"`
	Started   int64   `json:"started"`
	Position  float64 `json:"position"`
	Total     float64 `json:"total"`
	Timestamp string  `json:"timestamp"`
}

type resumePos struct {
	Position float64 `json:"position"`
	Total    float64 `json:"total"`
	TS       int64   `json:"ts"`
}

type downloadJob struct {
	URL     string `json:"url"`
	Feed    string `json:"feed"`
	Dir     string `json:"dir"`
	Outtmpl string `json:"outtmpl"`
	Mode    string `json:"mode"`
	Started int64  `json:"started"`
}

var (
	cfgCache     map[string]string
	jobs         = map[int]downloadJob{} // exec id -> job
	seekAttempts = map[string]int{}      // episode path/url -> attempts
	syncing      bool
	homeDir      string
)

func main() {}
func init() { cliamp.Handle = handle }

func handle(method string, params json.RawMessage) (any, error) {
	switch {
	case strings.HasPrefix(method, "command."):
		return handleCommand(strings.TrimPrefix(method, "command."), params)
	case method == "key":
		return handleKey(params)
	case method == "app.start":
		return nil, onStart()
	case method == "app.quit":
		return nil, onQuit()
	case method == "track.change":
		return nil, onTrackChange(params)
	case method == "track.scrobble":
		return nil, onTrackScrobble(params)
	case method == "playback.state":
		return nil, onPlaybackState(params)
	case method == "timer":
		return nil, onTimer(params)
	case method == "exec.exit":
		return nil, onExecExit(params)
	default:
		return nil, nil
	}
}

func handleCommand(name string, params json.RawMessage) (any, error) {
	var args []string
	_ = json.Unmarshal(params, &args)
	switch name {
	case "help":
		return cmdHelp(), nil
	case "login":
		return cmdLogin(args), nil
	case "logout":
		return cmdLogout(), nil
	case "sync":
		_, msg := engineSync()
		return msg, nil
	case "adopt":
		ok, msg := subsAdopt()
		if ok {
			playlistSyncSources()
			_ = call("ui.message", map[string]any{"text": "gpodder: " + msg}, nil)
		}
		return msg, nil
	case "pull":
		_, msg := subsPull()
		return msg, nil
	case "push":
		_, msg := subsPush()
		return msg, nil
	case "subscriptions":
		return cmdSubscriptions(), nil
	case "subscribe":
		return cmdSubscribe(args), nil
	case "unsubscribe":
		return cmdUnsubscribe(args), nil
	case "feeds":
		return cmdFeeds(), nil
	case "feed":
		return cmdFeed(args), nil
	case "playlist":
		_, msg := playlistSyncSources()
		return msg, nil
	case "download":
		return cmdDownload(args), nil
	case "downloads":
		return cmdDownloads(), nil
	case "positions":
		return cmdPositions(), nil
	case "status":
		return cmdStatus(), nil
	default:
		return "unknown command: " + name, nil
	}
}

func handleKey(params json.RawMessage) (any, error) {
	var p struct {
		Key string `json:"key"`
	}
	_ = json.Unmarshal(params, &p)
	switch p.Key {
	case "alt+g":
		_, msg := engineSync()
		_ = logInfo(msg)
		_ = call("ui.message", map[string]any{"text": "gpodder: " + msg}, nil)
		return nil, nil
	case "alt+p":
		_, msg := playlistSyncSources()
		_ = call("ui.message", map[string]any{"text": msg}, nil)
		_ = logInfo(msg)
		return nil, nil
	case "alt+d":
		return nil, cmdDownloadCurrent()
	}
	return nil, nil
}

func onStart() error {
	if configBool("auto_sync", true) {
		interval := configInt("sync_interval_secs", 3600)
		_ = call("timer.every", map[string]any{"id": "autosync", "seconds": float64(interval)}, nil)
		_ = logInfo("auto-sync enabled (every " + strconv.Itoa(interval) + "s)")
	}
	flushEvery := configInt("flush_interval_secs", 300)
	_ = call("timer.every", map[string]any{"id": "flush", "seconds": float64(flushEvery)}, nil)
	posEvery := configInt("position_sync_secs", 30)
	_ = call("timer.every", map[string]any{"id": "positions", "seconds": float64(posEvery)}, nil)
	_, _ = playlistWrite()
	return nil
}

func onQuit() error {
	path := trackPath()
	if path == "" {
		return nil
	}
	pos, dur := playerPositionDuration()
	playbackReport(path, pos, dur)
	return nil
}

func onTrackChange(params json.RawMessage) error {
	var t struct {
		Path string `json:"path"`
	}
	_ = json.Unmarshal(params, &t)
	if t.Path == "" {
		t.Path = trackPath()
	}
	playbackResumeTo(t.Path)
	return nil
}

func onTrackScrobble(params json.RawMessage) error {
	var t struct {
		Path       string  `json:"path"`
		Duration   float64 `json:"duration"`
		PlayedSecs float64 `json:"played_secs"`
	}
	_ = json.Unmarshal(params, &t)
	if t.Path == "" {
		return nil
	}
	dur := t.Duration
	if dur <= 0 {
		dur = t.PlayedSecs
	}
	pos := t.Duration
	if pos <= 0 {
		pos = t.PlayedSecs
	}
	playbackReport(t.Path, pos, dur)
	return nil
}

func onPlaybackState(params json.RawMessage) error {
	var ev struct {
		Path     string  `json:"path"`
		Status   string  `json:"status"`
		Position float64 `json:"position"`
		Duration float64 `json:"duration"`
	}
	_ = json.Unmarshal(params, &ev)
	if ev.Path == "" {
		ev.Path = trackPath()
	}
	if ev.Path == "" || !configBool("scrobble", true) {
		return nil
	}
	actionsRecord(ev.Path, ev.Position, ev.Duration)
	if ev.Status == "paused" || ev.Status == "stopped" {
		playbackUpload(ev.Path, ev.Position, ev.Duration)
	}
	return nil
}

func onTimer(params json.RawMessage) error {
	var t struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(params, &t)
	switch {
	case t.ID == "autosync":
		engineAutoSync()
	case t.ID == "flush":
		if authUsername() != "" {
			_, _ = actionsFlush()
		}
	case t.ID == "positions":
		if playerState() != "playing" {
			return nil
		}
		path := trackPath()
		if path == "" {
			return nil
		}
		pos, dur := playerPositionDuration()
		playbackReport(path, pos, dur)
	case strings.HasPrefix(t.ID, "seek:"):
		key := strings.TrimPrefix(t.ID, "seek:")
		trySeek(key)
	}
	return nil
}

func onExecExit(params json.RawMessage) error {
	var ev struct {
		ID   int `json:"id"`
		Code int `json:"code"`
	}
	_ = json.Unmarshal(params, &ev)
	job, ok := jobs[ev.ID]
	if !ok {
		return nil
	}
	delete(jobs, ev.ID)
	downloadFinish(job, ev.Code)
	return nil
}

// ---------- host helpers ----------

func call(method string, params, result any) error { return cliamp.Call(method, params, result) }

func logInfo(msg string) error {
	return call("log", map[string]any{"level": "info", "message": msg}, nil)
}
func logWarn(msg string) error {
	return call("log", map[string]any{"level": "warn", "message": msg}, nil)
}
func logError(msg string) error {
	return call("log", map[string]any{"level": "error", "message": msg}, nil)
}

func uiMessage(text string) { _ = call("ui.message", map[string]any{"text": text}, nil) }

func loadConfig() map[string]string {
	if cfgCache != nil {
		return cfgCache
	}
	cfg := map[string]string{}
	_ = call("config", map[string]any{}, &cfg)
	cfgCache = cfg
	return cfg
}

func configGet(key string, def ...string) string {
	cfg := loadConfig()
	if v, ok := cfg[key]; ok && v != "" {
		return v
	}
	if len(def) > 0 {
		return def[0]
	}
	return ""
}

func configBool(key string, def bool) bool {
	v := strings.TrimSpace(strings.ToLower(configGet(key, "")))
	if v == "" {
		return def
	}
	switch v {
	case "true", "1", "yes", "on":
		return true
	case "false", "0", "no", "off":
		return false
	default:
		return def
	}
}

func configInt(key string, def int) int {
	v := strings.TrimSpace(configGet(key, ""))
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return def
	}
	return n
}

func storeGet(key string, out any) bool {
	var raw json.RawMessage
	if err := call("store.get", map[string]any{"key": key}, &raw); err != nil {
		return false
	}
	if len(raw) == 0 || string(raw) == "null" {
		return false
	}
	return json.Unmarshal(raw, out) == nil
}

func storeSet(key string, value any) {
	_ = call("store.set", map[string]any{"key": key, "value": value}, nil)
}
func storeDelete(key string) { _ = call("store.delete", map[string]any{"key": key}, nil) }

func storeString(key string) string {
	var s string
	if storeGet(key, &s) {
		return s
	}
	// may have been stored as non-string JSON
	var v any
	if storeGet(key, &v) {
		return fmt.Sprint(v)
	}
	return ""
}

func storeInt64(key string) int64 {
	var n int64
	if storeGet(key, &n) {
		return n
	}
	var f float64
	if storeGet(key, &f) {
		return int64(f)
	}
	var s string
	if storeGet(key, &s) {
		n, _ = strconv.ParseInt(s, 10, 64)
		return n
	}
	return 0
}

func storeBool(key string) bool {
	var b bool
	if storeGet(key, &b) {
		return b
	}
	var s string
	if storeGet(key, &s) {
		return s == "true" || s == "1"
	}
	return false
}

func storeStringSlice(key string) []string {
	var out []string
	if storeGet(key, &out) {
		return out
	}
	return []string{}
}

func storeStringMap(key string) map[string]string {
	out := map[string]string{}
	storeGet(key, &out)
	if out == nil {
		out = map[string]string{}
	}
	return out
}

func storeResume() map[string]resumePos {
	out := map[string]resumePos{}
	storeGet("resume", &out)
	if out == nil {
		out = map[string]resumePos{}
	}
	return out
}

func storeActionsQueue() []action {
	var out []action
	if storeGet("pending_actions", &out) {
		return out
	}
	return []action{}
}

// ---------- util ----------

func trim(s string) string { return strings.TrimSpace(s) }

func hasString(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

func filterStrings(list []string, keep func(string) bool) []string {
	out := make([]string, 0, len(list))
	for _, x := range list {
		if keep(x) {
			out = append(out, x)
		}
	}
	return out
}

func isoNow() string { return time.Now().UTC().Format("2006-01-02T15:04:05Z") }

func isoToEpoch(s string) int64 {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0
	}
	layouts := []string{"2006-01-02T15:04:05Z", "2006-01-02T15:04:05", "2006-01-02T15:04Z"}
	for _, l := range layouts {
		if t, err := time.Parse(l, s); err == nil {
			return t.Unix()
		}
	}
	// try to parse without seconds if weird format
	re := regexp.MustCompile(`^(\d{4})-(\d{2})-(\d{2})T(\d{2}):(\d{2})(?::(\d{2}))?`)
	m := re.FindStringSubmatch(s)
	if m == nil {
		return 0
	}
	y, _ := strconv.Atoi(m[1])
	mo, _ := strconv.Atoi(m[2])
	d, _ := strconv.Atoi(m[3])
	h, _ := strconv.Atoi(m[4])
	mi, _ := strconv.Atoi(m[5])
	sec := 0
	if m[6] != "" {
		sec, _ = strconv.Atoi(m[6])
	}
	return time.Date(y, time.Month(mo), d, h, mi, sec, 0, time.UTC).Unix()
}

func sanitize(s string) string {
	re := regexp.MustCompile(`[^A-Za-z0-9_-]+`)
	s = re.ReplaceAllString(s, "-")
	s = strings.Trim(s, "-")
	re2 := regexp.MustCompile(`-+`)
	return re2.ReplaceAllString(s, "-")
}

func pruneStringMap(m map[string]string, max int) map[string]string {
	if len(m) <= max {
		return m
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := map[string]string{}
	for _, k := range keys[len(keys)-max:] {
		out[k] = m[k]
	}
	return out
}

func pruneResume(m map[string]resumePos, max int) map[string]resumePos {
	if len(m) <= max {
		return m
	}
	type kv struct {
		k  string
		v  resumePos
		ts int64
	}
	arr := make([]kv, 0, len(m))
	for k, v := range m {
		arr = append(arr, kv{k: k, v: v, ts: v.TS})
	}
	sort.Slice(arr, func(i, j int) bool { return arr[i].ts < arr[j].ts })
	out := map[string]resumePos{}
	for _, it := range arr[len(arr)-max:] {
		out[it.k] = it.v
	}
	return out
}

func pruneActions(list []action, max int) []action {
	if len(list) <= max {
		return list
	}
	return list[len(list)-max:]
}

func fileNameFromURL(raw string) string {
	u, err := url.Parse(raw)
	name := ""
	if err == nil {
		name = filepath.Base(u.Path)
	}
	if name == "" || name == "." || name == "/" {
		name = "episode.mp3"
	}
	name = sanitize(strings.TrimSuffix(name, filepath.Ext(name)))
	if name == "" {
		name = "episode"
	}
	ext := ".mp3"
	if err == nil {
		e := filepath.Ext(u.Path)
		if e != "" && len(e) <= 5 {
			ext = e
		}
	}
	return name + ext
}

// ---------- config / auth ----------

func authUsername() string {
	u := configGet("username")
	if u != "" {
		return u
	}
	return storeString("username")
}

func authPassword() string {
	p := configGet("password")
	if p != "" {
		return p
	}
	var secret string
	if err := call("credentials.get", map[string]any{"key": "password"}, &secret); err == nil && strings.TrimSpace(secret) != "" {
		return secret
	}
	return storeString("password")
}

func authHeader() string {
	u := authUsername()
	p := authPassword()
	if u == "" || p == "" {
		return ""
	}
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(u+":"+p))
}

func apiBaseURL() string {
	base := configGet("server", "https://gpodder.net")
	return strings.TrimRight(base, "/")
}

type httpResp struct {
	Status int    `json:"status"`
	Body   string `json:"body"`
}

func httpGet(rawURL string, headers map[string]string) (string, int) {
	var resp httpResp
	err := call("http.get", map[string]any{"url": rawURL, "headers": headers}, &resp)
	if err != nil {
		// some hosts may return body directly? keep safe
		return "", 0
	}
	return resp.Body, resp.Status
}

func httpPostJSON(rawURL string, payload any, headers map[string]string) (string, int) {
	var resp httpResp
	err := call("http.post", map[string]any{"url": rawURL, "headers": headers, "json": payload}, &resp)
	if err != nil {
		return "", 0
	}
	return resp.Body, resp.Status
}

func apiHeaders() map[string]string {
	h := map[string]string{"User-Agent": userAgent}
	if ah := authHeader(); ah != "" {
		h["Authorization"] = ah
	}
	return h
}

func apiGet(path string) (string, int) { return httpGet(apiBaseURL()+path, apiHeaders()) }
func apiPost(path string, payload any) (string, int) {
	return httpPostJSON(apiBaseURL()+path, payload, apiHeaders())
}

// ---------- rss/xml helpers ----------

func decodeXML(s string) string {
	r := strings.NewReplacer(
		"&amp;", "&", "&lt;", "<", "&gt;", ">", "&quot;", "\"", "&#39;", "'",
	)
	s = r.Replace(s)
	reNum := regexp.MustCompile(`&#(\d+);`)
	s = reNum.ReplaceAllStringFunc(s, func(m string) string {
		n := reNum.FindStringSubmatch(m)
		if len(n) < 2 {
			return m
		}
		v, err := strconv.Atoi(n[1])
		if err != nil || v < 0 || v > 0x10FFFF {
			return m
		}
		return string(rune(v))
	})
	return s
}

func rssTitle(body string) string {
	re := regexp.MustCompile(`(?is)<title>(.*?)</title>`)
	m := re.FindStringSubmatch(body)
	if len(m) < 2 {
		return ""
	}
	t := decodeXML(m[1])
	t = regexp.MustCompile(`(?is)^\s*<!\[CDATA\[(.*)\]\]>\s*$`).ReplaceAllString(t, "$1")
	t = strings.Join(strings.Fields(t), " ")
	return trim(t)
}

func rssEnclosures(body string) []string {
	out := []string{}
	re1 := regexp.MustCompile(`(?is)<enclosure[^>]*url="([^"]+)"[^>]*/?>`)
	for _, m := range re1.FindAllStringSubmatch(body, -1) {
		if len(m) > 1 {
			out = append(out, decodeXML(m[1]))
		}
	}
	re2 := regexp.MustCompile(`(?is)<enclosure[^>]*url='([^']+)'[^>]*/?>`)
	for _, m := range re2.FindAllStringSubmatch(body, -1) {
		if len(m) > 1 {
			out = append(out, decodeXML(m[1]))
		}
	}
	return out
}

func rssFetch(rawURL string) (string, bool) {
	body, status := httpGet(rawURL, map[string]string{"User-Agent": userAgent})
	if status != 200 || strings.TrimSpace(body) == "" {
		return "", false
	}
	return body, true
}

// ---------- device ----------

func deviceDefaultID() string {
	host := firstNonEmpty(os.Getenv("HOSTNAME"), os.Getenv("COMPUTERNAME"), os.Getenv("USER"), "desktop")
	id := "cliamp-" + sanitize(host)
	if len(id) > 32 {
		id = id[:32]
	}
	return id
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func deviceID() string {
	id := storeString("device_id")
	if id == "" {
		id = configGet("device_id")
	}
	if id == "" {
		id = deviceDefaultID()
		storeSet("device_id", id)
	}
	return id
}

func deviceCaption() string {
	return configGet("device_name", "cliamp on "+firstNonEmpty(os.Getenv("HOSTNAME"), os.Getenv("USER"), "this machine"))
}

func deviceRegister() (bool, string) {
	user := authUsername()
	if user == "" {
		return false, "no username configured"
	}
	id := deviceID()
	body, status := apiPost("/api/2/devices/"+user+"/"+id+".json", map[string]any{
		"caption": deviceCaption(),
		"type":    "desktop",
	})
	_ = body
	if status == 200 || status == 201 || status == 204 {
		storeSet("device_registered", true)
		return true, "device '" + id + "' registered"
	}
	return false, "device registration failed (HTTP " + strconv.Itoa(status) + ")"
}

// ---------- subscriptions ----------

func subsList() []string     { return storeStringSlice("subscriptions") }
func subsSave(list []string) { storeSet("subscriptions", list) }

func subsApplyUpdates(list []string, updateURLs [][]string) []string {
	for _, pair := range updateURLs {
		if len(pair) < 2 {
			continue
		}
		oldURL, newURL := pair[0], pair[1]
		if newURL == "" {
			continue
		}
		for i, u := range list {
			if u == oldURL {
				list[i] = newURL
			}
		}
	}
	return list
}

func subsPull() (bool, string) {
	user := authUsername()
	if user == "" {
		return false, "no username configured"
	}
	id := deviceID()
	since := storeInt64("sub_since")
	path := "/api/2/subscriptions/" + user + "/" + id + ".json?since=" + strconv.FormatInt(since, 10)
	body, status := apiGet(path)
	if status == 404 {
		_, _ = deviceRegister()
		body, status = apiGet(path)
	}
	if status != 200 {
		return false, "pull failed (HTTP " + strconv.Itoa(status) + ")"
	}
	var data struct {
		Add        []string   `json:"add"`
		Remove     []string   `json:"remove"`
		UpdateURLs [][]string `json:"update_urls"`
		Timestamp  int64      `json:"timestamp"`
	}
	if err := json.Unmarshal([]byte(body), &data); err != nil {
		return false, "pull returned invalid JSON"
	}
	list := subsList()
	for _, u := range data.Add {
		if !hasString(list, u) {
			list = append(list, u)
		}
	}
	for _, u := range data.Remove {
		list = filterStrings(list, func(x string) bool { return x != u })
	}
	list = subsApplyUpdates(list, data.UpdateURLs)
	if data.Timestamp != 0 {
		storeSet("sub_since", data.Timestamp)
	}
	subsSave(list)
	return true, "pulled " + strconv.Itoa(len(data.Add)) + " added, " + strconv.Itoa(len(data.Remove)) + " removed"
}

func subsPush() (bool, string) {
	user := authUsername()
	if user == "" {
		return false, "no username configured"
	}
	add := storeStringSlice("pending_add")
	remove := storeStringSlice("pending_remove")
	if len(add) == 0 && len(remove) == 0 {
		return true, "no local changes"
	}
	body, status := apiPost("/api/2/subscriptions/"+user+"/"+deviceID()+".json", map[string]any{
		"add":    add,
		"remove": remove,
	})
	if status != 200 {
		return false, "push failed (HTTP " + strconv.Itoa(status) + ")"
	}
	var data struct {
		Timestamp int64 `json:"timestamp"`
	}
	_ = json.Unmarshal([]byte(body), &data)
	if data.Timestamp != 0 {
		storeSet("sub_since", data.Timestamp)
	}
	storeSet("pending_add", []string{})
	storeSet("pending_remove", []string{})
	return true, "pushed " + strconv.Itoa(len(add)) + " added, " + strconv.Itoa(len(remove)) + " removed"
}

func subsAdd(rawURL string) (bool, string) {
	u := trim(rawURL)
	if u == "" {
		return false, "usage: gpodder-sync subscribe <feed-url>"
	}
	list := subsList()
	if hasString(list, u) {
		return false, "already subscribed"
	}
	list = append(list, u)
	subsSave(list)
	pendingAdd := storeStringSlice("pending_add")
	if !hasString(pendingAdd, u) {
		pendingAdd = append(pendingAdd, u)
		storeSet("pending_add", pendingAdd)
	}
	storeSet("pending_remove", filterStrings(storeStringSlice("pending_remove"), func(x string) bool { return x != u }))
	return true, "subscribed locally (run 'gpodder-sync sync' to push)"
}

func subsRemove(rawURL string) (bool, string) {
	u := trim(rawURL)
	if u == "" {
		return false, "usage: gpodder-sync unsubscribe <feed-url>"
	}
	list := subsList()
	if !hasString(list, u) {
		return false, "not subscribed"
	}
	subsSave(filterStrings(list, func(x string) bool { return x != u }))
	pendingRemove := storeStringSlice("pending_remove")
	if !hasString(pendingRemove, u) {
		pendingRemove = append(pendingRemove, u)
		storeSet("pending_remove", pendingRemove)
	}
	storeSet("pending_add", filterStrings(storeStringSlice("pending_add"), func(x string) bool { return x != u }))
	return true, "unsubscribed locally (run 'gpodder-sync sync' to push)"
}

func subsShouldAdopt() bool {
	if storeBool("adopted") {
		return false
	}
	if len(subsList()) > 0 || len(storeStringSlice("pending_add")) > 0 {
		return false
	}
	return true
}

func subsAdopt() (bool, string) {
	user := authUsername()
	if user == "" {
		return false, "no username configured"
	}
	list := subsList()
	added := []string{}
	add := func(u string) {
		if u == "" || hasString(list, u) || hasString(added, u) {
			return
		}
		added = append(added, u)
	}
	devicesOK := false
	body, status := apiGet("/api/2/devices/" + user + ".json")
	if status == 200 && body != "" {
		devicesOK = true
		var devices []struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal([]byte(body), &devices); err == nil {
			for _, dev := range devices {
				if strings.TrimSpace(dev.ID) == "" {
					continue
				}
				collect := func(urlStr string) {}
				_ = collect
				b2, st2 := apiGet("/api/2/subscriptions/" + user + "/" + dev.ID + ".json")
				if st2 == 200 && b2 != "" {
					var arr []string
					if err := json.Unmarshal([]byte(b2), &arr); err == nil {
						for _, u := range arr {
							add(u)
						}
					}
				}
			}
		}
	}
	// also check this device
	b2, st2 := apiGet("/api/2/subscriptions/" + user + "/" + deviceID() + ".json")
	if st2 == 200 && b2 != "" {
		var arr []string
		if err := json.Unmarshal([]byte(b2), &arr); err == nil {
			for _, u := range arr {
				add(u)
			}
		}
	}
	if len(added) == 0 {
		if devicesOK {
			storeSet("adopted", true)
		}
		return true, "no new subscriptions to adopt"
	}
	list = append(list, added...)
	subsSave(list)
	pending := storeStringSlice("pending_add")
	for _, u := range added {
		if !hasString(pending, u) {
			pending = append(pending, u)
		}
	}
	storeSet("pending_add", pending)
	storeSet("adopted", true)
	return true, "adopted " + strconv.Itoa(len(added)) + " new subscription(s) from your devices; run 'gpodder-sync sync' to upload"
}

// ---------- actions / resume ----------

func actionsBuild(feed, episode string, position, total float64) action {
	return action{
		Podcast:   feed,
		Episode:   episode,
		Device:    deviceID(),
		Action:    "play",
		Started:   time.Now().Unix(),
		Position:  position,
		Total:     total,
		Timestamp: isoNow(),
	}
}

func actionsPull() (bool, string) {
	user := authUsername()
	if user == "" {
		return false, "no username configured"
	}
	since := storeInt64("actions_since")
	body, status := apiGet("/api/2/episodes/" + user + ".json?since=" + strconv.FormatInt(since, 10) + "&aggregated=true")
	if status != 200 {
		return false, "pull actions failed (HTTP " + strconv.Itoa(status) + ")"
	}
	var data struct {
		Timestamp int64 `json:"timestamp"`
		Actions   []struct {
			Episode   string   `json:"episode"`
			Position  *float64 `json:"position"`
			Total     *float64 `json:"total"`
			Timestamp string   `json:"timestamp"`
		} `json:"actions"`
	}
	if err := json.Unmarshal([]byte(body), &data); err != nil {
		return false, "pull actions returned invalid JSON"
	}
	if data.Timestamp != 0 {
		storeSet("actions_since", data.Timestamp)
	}
	stored := storeResume()
	count := 0
	for _, a := range data.Actions {
		if a.Episode == "" || a.Position == nil || *a.Position <= 0 {
			continue
		}
		ts := isoToEpoch(a.Timestamp)
		cur, ok := stored[a.Episode]
		if !ok || ts >= cur.TS {
			pos := *a.Position
			total := 0.0
			if a.Total != nil {
				total = *a.Total
			}
			stored[a.Episode] = resumePos{Position: pos, Total: total, TS: ts}
		}
		count++
	}
	stored = pruneResume(stored, storeLimit)
	storeSet("resume", stored)
	return true, "stored " + strconv.Itoa(count) + " episode action(s)"
}

func actionsUpload(list []action) (bool, string) {
	if len(list) == 0 {
		return true, ""
	}
	user := authUsername()
	if user == "" {
		actionsQueue(list)
		return false, "no username configured"
	}
	_, status := apiPost("/api/2/episodes/"+user+".json", list)
	if status != 200 {
		actionsQueue(list)
		return false, "upload actions failed (HTTP " + strconv.Itoa(status) + ")"
	}
	// Do not advance actions_since from upload response: it is not a pull cursor.
	return true, ""
}

func actionsQueue(list []action) {
	queued := storeActionsQueue()
	queued = append(queued, list...)
	queued = pruneActions(queued, queueLimit)
	storeSet("pending_actions", queued)
}

func actionsFlush() (bool, string) {
	queued := storeActionsQueue()
	if len(queued) == 0 {
		return true, "no pending actions"
	}
	user := authUsername()
	if user == "" {
		return false, "no username configured"
	}
	_, status := apiPost("/api/2/episodes/"+user+".json", queued)
	if status != 200 {
		return false, "flush failed (HTTP " + strconv.Itoa(status) + ")"
	}
	// Do not advance actions_since from upload response.
	storeSet("pending_actions", []action{})
	return true, "flushed " + strconv.Itoa(len(queued)) + " pending action(s)"
}

func actionsFeedFor(episode string) string {
	if episode == "" {
		return ""
	}
	m := storeStringMap("episode_feed")
	return m[episode]
}

func actionsEpisodeFor(path string) string {
	if path == "" {
		return ""
	}
	files := storeStringMap("local_files")
	if v, ok := files[path]; ok && v != "" {
		return v
	}
	return path
}

func actionsFeedForPath(path string) string {
	if path == "" {
		return ""
	}
	episode := actionsEpisodeFor(path)
	if f := actionsFeedFor(episode); f != "" {
		return f
	}
	return actionsFeedFor(path)
}

func actionsResumeFor(episode string) (resumePos, bool) {
	if episode == "" {
		return resumePos{}, false
	}
	m := storeResume()
	v, ok := m[episode]
	return v, ok
}

func actionsRecord(path string, position, total float64) string {
	if path == "" || position <= 0 {
		return ""
	}
	episode := actionsEpisodeFor(path)
	feed := actionsFeedForPath(path)
	if feed == "" {
		return ""
	}
	resume := storeResume()
	resume[episode] = resumePos{Position: position, Total: total, TS: time.Now().Unix()}
	storeSet("resume", pruneResume(resume, storeLimit))
	return feed
}

func actionsRememberLocal(path, episodeURL string) {
	if path == "" || episodeURL == "" {
		return
	}
	files := storeStringMap("local_files")
	files[path] = episodeURL
	storeSet("local_files", pruneStringMap(files, storeLimit))
}

func actionsRememberFeed(feedURL, body string) {
	if body == "" {
		return
	}
	m := storeStringMap("episode_feed")
	for _, ep := range rssEnclosures(body) {
		m[ep] = feedURL
	}
	storeSet("episode_feed", pruneStringMap(m, storeLimit))
}

func actionsMapEpisode(episode, feedURL string) {
	if episode == "" {
		return
	}
	m := storeStringMap("episode_feed")
	m[episode] = feedURL
	storeSet("episode_feed", pruneStringMap(m, storeLimit))
}

// ---------- playback ----------

func playbackUpload(path string, position, total float64) (bool, string) {
	if !configBool("scrobble", true) || path == "" {
		return false, "scrobble disabled or no path"
	}
	// a few seconds in would overwrite another device's progress on the server
	if position < resumeMinPos {
		return false, "position < 15s"
	}
	feed := actionsFeedForPath(path)
	if feed == "" {
		return false, "episode not mapped to a synced feed"
	}
	_, errMsg := actionsUpload([]action{actionsBuild(feed, actionsEpisodeFor(path), position, total)})
	if errMsg != "" {
		_ = logWarn("position upload: " + errMsg)
		return false, errMsg
	}
	_ = call("ui.message", map[string]any{"text": "gpodder: synced position " + trimFloat(position) + "s"}, nil)
	_ = logInfo("position uploaded: " + trimFloat(position) + "s")
	return true, ""
}

func playbackReport(path string, position, total float64) (bool, string) {
	if !configBool("scrobble", true) || path == "" {
		return false, "scrobble disabled or no path"
	}
	feed := actionsRecord(path, position, total)
	if feed == "" {
		if position < resumeMinPos {
			return false, "position < 15s"
		}
		return false, "episode not mapped to a synced feed"
	}
	return playbackUpload(path, position, total)
}

func playbackResumeTo(path string) {
	if path == "" {
		return
	}
	episode := actionsEpisodeFor(path)
	rp, ok := actionsResumeFor(episode)
	if !ok || rp.Position < resumeMinPos {
		return
	}
	if rp.Total > 0 && rp.Position >= rp.Total*resumeMaxFrac {
		return
	}
	seekAttempts[path] = 0
	_ = call("timer.after", map[string]any{"id": "seek:" + path, "seconds": seekDelay}, nil)
}

func trySeek(path string) {
	attempt := seekAttempts[path] + 1
	seekAttempts[path] = attempt
	if attempt > seekRetries {
		delete(seekAttempts, path)
		return
	}
	rp, ok := actionsResumeFor(actionsEpisodeFor(path))
	if !ok {
		delete(seekAttempts, path)
		return
	}
	cur, _ := playerPositionDuration()
	if cur >= rp.Position-seekTol {
		delete(seekAttempts, path)
		return
	}
	_ = call("player.seek", map[string]any{"seconds": rp.Position}, nil)
	_ = call("timer.after", map[string]any{"id": "seek:" + path, "seconds": seekDelay}, nil)
}

func playerState() string {
	var st struct {
		Status string `json:"status"`
	}
	if err := call("player.get", map[string]any{}, &st); err != nil {
		return ""
	}
	return st.Status
}

func playerPositionDuration() (float64, float64) {
	var st struct {
		Position float64 `json:"position"`
		Duration float64 `json:"duration"`
	}
	if err := call("player.get", map[string]any{}, &st); err != nil {
		return 0, 0
	}
	return st.Position, st.Duration
}

func trackPath() string {
	var t struct {
		Path string `json:"path"`
	}
	if err := call("track.get", map[string]any{}, &t); err != nil {
		return ""
	}
	return t.Path
}

func trackIsStream() bool {
	var t struct {
		Stream bool `json:"stream"`
	}
	if err := call("track.get", map[string]any{}, &t); err != nil {
		return false
	}
	return t.Stream
}

// ---------- metadata ----------

func metadataRefresh(feedURL string) bool {
	body, ok := rssFetch(feedURL)
	if !ok {
		return false
	}
	title := rssTitle(body)
	if title != "" {
		titles := storeStringMap("feed_titles")
		titles[feedURL] = title
		storeSet("feed_titles", titles)
	}
	actionsRememberFeed(feedURL, body)
	return true
}

func metadataForget(feedURL string) {
	titles := storeStringMap("feed_titles")
	if _, ok := titles[feedURL]; ok {
		delete(titles, feedURL)
		storeSet("feed_titles", titles)
	}
	m := storeStringMap("episode_feed")
	changed := false
	for ep, feed := range m {
		if feed == feedURL {
			delete(m, ep)
			changed = true
		}
	}
	if changed {
		storeSet("episode_feed", m)
	}
}

// ---------- playlist ----------

func playlistDir() string {
	home, _ := os.UserHomeDir()
	if home == "" {
		home = os.Getenv("HOME")
	}
	if home == "" {
		home = "."
	}
	return filepath.Join(home, ".config", "cliamp", "playlists")
}

func playlistPath() string { return filepath.Join(playlistDir(), "podcasts.toml") }

func playlistIsEnabled(urlStr string) bool {
	enabled := map[string]bool{}
	storeGet("feed_enabled", &enabled)
	if enabled == nil {
		return true
	}
	v, ok := enabled[urlStr]
	if !ok {
		return true
	}
	return v
}

func playlistSetEnabled(urlStr string, on bool) {
	enabled := map[string]bool{}
	storeGet("feed_enabled", &enabled)
	if enabled == nil {
		enabled = map[string]bool{}
	}
	enabled[urlStr] = on
	storeSet("feed_enabled", enabled)
}

func playlistEnabled() []string {
	out := []string{}
	for _, u := range subsList() {
		if playlistIsEnabled(u) {
			out = append(out, u)
		}
	}
	return out
}

func playlistTitleFor(urlStr string) string {
	titles := storeStringMap("feed_titles")
	if t := strings.TrimSpace(titles[urlStr]); t != "" {
		return t
	}
	u, err := url.Parse(urlStr)
	host := urlStr
	if err == nil && u.Host != "" {
		host = u.Host
	}
	host = strings.TrimPrefix(host, "www.")
	return host
}

func tomlEscape(s string) string {
	s = strings.ReplaceAll(s, "\\", "\\\\")
	s = strings.ReplaceAll(s, "\"", "\\\"")
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	return "\"" + s + "\""
}

func playlistWrite() (bool, string) {
	urls := playlistEnabled()
	lines := []string{"# generated by cliamp-plugin-gpodder-sync -- do not edit"}
	for _, u := range urls {
		lines = append(lines, "")
		lines = append(lines, "[[track]]")
		lines = append(lines, "path = "+tomlEscape(u))
		lines = append(lines, "title = "+tomlEscape(playlistTitleFor(u)))
		lines = append(lines, "feed = true")
	}
	if err := call("fs.mkdir", map[string]any{"path": playlistDir()}, nil); err != nil {
		// ignore mkdir errors, write may still work
	}
	content := strings.Join(lines, "\n") + "\n"
	if err := call("fs.write", map[string]any{"path": playlistPath(), "content": content}, nil); err != nil {
		return false, "could not write " + playlistPath() + " (" + err.Error() + ")"
	}
	return true, "wrote " + strconv.Itoa(len(urls)) + " feed(s) to " + playlistPath()
}

func playlistSyncSources() (bool, string) {
	urls := playlistEnabled()
	refreshed := 0
	for _, u := range urls {
		if metadataRefresh(u) {
			refreshed++
		}
	}
	_, msg := playlistWrite()
	if refreshed > 0 {
		msg = "refreshed " + strconv.Itoa(refreshed) + " feed(s); " + msg
	}
	return true, msg
}

// ---------- download ----------

func defaultDownloadBaseDir() string {
	home, _ := os.UserHomeDir()
	if home == "" {
		home = os.Getenv("HOME")
	}
	if home == "" {
		home = "."
	}
	return filepath.Join(home, ".local", "share", "cliamp", "podcasts")
}

func downloadBaseDir() string {
	if v := strings.TrimSpace(configGet("download_dir")); v != "" {
		return v
	}
	return defaultDownloadBaseDir()
}

func downloadDestDir(feedURL string) string {
	base := downloadBaseDir()
	title := playlistTitleFor(feedURL)
	if strings.TrimSpace(title) == "" {
		title = "unknown-feed"
	}
	return filepath.Join(base, sanitize(title))
}

func downloadRegistry() map[string]string { return storeStringMap("downloads") }

func downloadRemember(episodeURL, path string) {
	reg := downloadRegistry()
	reg[episodeURL] = path
	storeSet("downloads", pruneStringMap(reg, storeLimit))
}

func downloadFindLocal(episodeURL string) string {
	reg := downloadRegistry()
	path := reg[episodeURL]
	if path == "" {
		return ""
	}
	var exists bool
	if err := call("fs.exists", map[string]any{"path": path}, &exists); err == nil && exists {
		return path
	}
	// stale entry
	delete(reg, episodeURL)
	storeSet("downloads", reg)
	return ""
}

func queueAddAndPlay(path string) {
	// queue.add accepts {path: ...}
	if err := call("queue.add", map[string]any{"path": path}, nil); err != nil {
		uiMessage("gpodder: could not queue " + path)
		_ = logWarn("queue add failed: " + err.Error())
		return
	}
	var q struct {
		Count int `json:"count"`
	}
	if err := call("queue.get", map[string]any{}, &q); err == nil {
		idx := q.Count - 1
		if idx >= 0 {
			_ = call("queue.jump", map[string]any{"index": idx}, nil)
		}
	}
}

func downloadStart(episodeURL, feedURL string) (bool, string) {
	if strings.TrimSpace(episodeURL) == "" {
		return false, "usage: gpodder-sync download <episode-url>"
	}
	if local := downloadFindLocal(episodeURL); local != "" {
		queueAddAndPlay(local)
		return true, "already downloaded: " + local
	}
	dir := downloadDestDir(feedURL)
	if err := call("fs.mkdir", map[string]any{"path": dir}, nil); err != nil {
		_ = logWarn("mkdir failed for " + dir + ": " + err.Error())
		// fallback to default location (also handles macOS-style paths configured on Linux)
		fallback := defaultDownloadBaseDir()
		dir = filepath.Join(fallback, sanitize(playlistTitleFor(feedURL)))
		if err2 := call("fs.mkdir", map[string]any{"path": dir}, nil); err2 != nil {
			_ = logWarn("mkdir fallback failed for " + dir + ": " + err2.Error())
		}
	}
	name := fileNameFromURL(episodeURL)
	out := filepath.Join(dir, name)
	tool := strings.TrimSpace(configGet("downloader", "yt-dlp"))
	if tool == "" {
		tool = "yt-dlp"
	}
	job := downloadJob{URL: episodeURL, Feed: feedURL, Dir: dir, Outtmpl: out, Mode: tool, Started: time.Now().Unix()}

	var args []string
	if tool == "curl" {
		ext := filepath.Ext(name)
		if ext == "" {
			ext = ".mp3"
		}
		out = filepath.Join(dir, "cliamp-"+strconv.FormatInt(time.Now().Unix(), 10)+ext)
		job.Outtmpl = out
		args = []string{"-L", "--fail", "--silent", "--show-error", "--max-time", "600", "-o", out, episodeURL}
	} else {
		tool = "yt-dlp"
		job.Mode = "yt-dlp"
		// Deterministic output so we can locate file after exec.exit (WASM host has no stdout capture).
		out = filepath.Join(dir, strings.TrimSuffix(name, filepath.Ext(name))+".%(ext)s")
		job.Outtmpl = filepath.Join(dir, strings.TrimSuffix(name, filepath.Ext(name))+".mp3")
		args = []string{"-o", out, "--print", "after_move:filepath", "--no-playlist", "--no-part", episodeURL}
	}
	var res struct {
		ID int `json:"id"`
	}
	err := call("exec.run", map[string]any{"binary": tool, "args": args, "timeout": 1800}, &res)
	if err != nil {
		// fallback to the other tool
		if tool == "yt-dlp" {
			out2 := filepath.Join(dir, "cliamp-"+strconv.FormatInt(time.Now().Unix(), 10)+".mp3")
			args2 := []string{"-L", "--fail", "--silent", "--show-error", "--max-time", "600", "-o", out2, episodeURL}
			var res2 struct{ ID int `json:"id"` }
			if err2 := call("exec.run", map[string]any{"binary": "curl", "args": args2, "timeout": 1800}, &res2); err2 == nil {
				job.Mode = "curl"
				job.Outtmpl = out2
				res = res2
				err = nil
			} else {
				return false, "download failed to start (" + tool + "): " + err.Error() + " (fallback curl: " + err2.Error() + ")"
			}
		} else {
			return false, "download failed to start (" + tool + "): " + err.Error()
		}
	}
	jobs[res.ID] = job
	actionsMapEpisode(episodeURL, feedURL)
	uiMessage("gpodder: downloading " + episodeURL)
	return true, "downloading to " + dir
}

func downloadFinish(job downloadJob, code int) {
	if code != 0 {
		uiMessage("gpodder: download failed (exit " + strconv.Itoa(code) + ")")
		_ = logError("download failed: " + job.URL + " (exit " + strconv.Itoa(code) + ")")
		return
	}
	path := job.Outtmpl
	var exists bool
	if err := call("fs.exists", map[string]any{"path": path}, &exists); err != nil || !exists {
		stem := strings.TrimSuffix(filepath.Base(job.Outtmpl), filepath.Ext(job.Outtmpl))
		if found := findDownloadedFile(job.Dir, stem); found != "" {
			path = found
			exists = true
		}
	}
	if !exists {
		// last resort: newest file in dir
		if found := newestFileInDir(job.Dir); found != "" {
			path = found
			exists = true
		}
	}
	if !exists {
		uiMessage("gpodder: download finished but file not found")
		_ = logWarn("download finished but file not found: " + job.Outtmpl)
		return
	}
	downloadRemember(job.URL, path)
	actionsRememberLocal(path, job.URL)
	if job.Feed != "" {
		actionsMapEpisode(job.URL, job.Feed)
	}
	uiMessage("gpodder: downloaded " + path)
	_ = logInfo("downloaded " + path)
	queueAddAndPlay(path)
}

func findDownloadedFile(dir, stem string) string {
	var names []string
	if err := call("fs.listdir", map[string]any{"path": dir}, &names); err != nil {
		return ""
	}
	best := ""
	for _, n := range names {
		if stem != "" && strings.Contains(n, stem) {
			p := filepath.Join(dir, n)
			var exists bool
			if err := call("fs.exists", map[string]any{"path": p}, &exists); err == nil && exists {
				if p > best {
					best = p
				}
			}
		}
	}
	return best
}

func newestFileInDir(dir string) string {
	var names []string
	if err := call("fs.listdir", map[string]any{"path": dir}, &names); err != nil {
		return ""
	}
	best := ""
	for _, n := range names {
		p := filepath.Join(dir, n)
		var exists bool
		if err := call("fs.exists", map[string]any{"path": p}, &exists); err == nil && exists {
			if p > best {
				best = p
			}
		}
	}
	return best
}

// ---------- engine ----------

func engineLogin() (bool, string) {
	user := authUsername()
	pass := authPassword()
	if user == "" || pass == "" {
		return false, "set [plugins.gpodder-sync] username/password in config.toml or run: gpodder-sync login <user> <pass>"
	}
	body, status := apiPost("/api/2/auth/"+user+"/login.json", map[string]any{})
	_ = body
	if status == 200 || status == 201 || status == 204 {
		msg := "logged in as " + user
		uiMessage("gpodder: " + msg)
		return true, msg
	}
	return false, "login failed (HTTP " + strconv.Itoa(status) + ")"
}

func engineLogout() string {
	for _, k := range []string{"username", "password", "device_id", "device_registered", "sub_since", "actions_since", "subscriptions", "adopted", "pending_add", "pending_remove", "pending_actions"} {
		storeDelete(k)
	}
	_, _ = playlistWrite()
	uiMessage("gpodder: logged out")
	return "logged out"
}

func engineSync() (bool, string) {
	syncing = true
	defer func() { syncing = false }()
	uiMessage("gpodder: syncing...")
	var messages []string
	okAll := true
	// upload current playback position first so manual sync includes current episode
	if p := trackPath(); p != "" {
		pos, dur := playerPositionDuration()
		if ok, reason := playbackReport(p, pos, dur); ok {
			messages = append(messages, "position: uploaded")
		} else if reason != "" {
			messages = append(messages, "position: "+reason)
			_ = logInfo("position not uploaded: " + reason)
		}
	}
	if !storeBool("device_registered") {
		if _, msg := deviceRegister(); msg != "" {
			_ = logInfo(msg)
		}
	}
	if subsShouldAdopt() {
		if _, msg := subsAdopt(); msg != "" {
			_ = logInfo(msg)
		}
	}
	for _, step := range []func() (bool, string){subsPull, subsPush, actionsFlush, actionsPull} {
		ok, msg := step()
		if msg != "" {
			messages = append(messages, msg)
		}
		if !ok {
			okAll = false
		}
	}
	_, pmsg := playlistSyncSources()
	if pmsg != "" {
		messages = append(messages, pmsg)
	}
	if okAll {
		uiMessage("gpodder: sync complete")
	} else {
		uiMessage("gpodder: sync finished with errors")
	}
	return okAll, strings.Join(messages, " | ")
}

func engineAutoSync() {
	if syncing {
		return
	}
	if authUsername() == "" {
		return
	}
	syncing = true
	defer func() { syncing = false }()
	if !storeBool("device_registered") {
		deviceRegister()
	}
	if subsShouldAdopt() {
		subsAdopt()
	}
	_, _ = subsPull()
	_, _ = subsPush()
	_, _ = actionsFlush()
	_, _ = playlistWrite()
	_ = logInfo("auto-sync complete")
}

// ---------- commands ----------

func cmdHelp() string {
	return strings.Join([]string{
		"gpodder-sync commands:",
		"  login [user] [pass]   verify credentials (credentials also via config.toml)",
		"  logout                clear credentials and local sync state",
		"  sync                  full two-way subscription sync",
		"  adopt                 pull subscriptions from all your devices into cliamp",
		"  pull                  fetch subscription changes from gpodder.net",
		"  push                  upload pending subscription changes",
		"  subscriptions         list synced feed urls",
		"  subscribe <url>       add a feed subscription locally",
		"  unsubscribe <url>     remove a feed subscription locally",
		"  feeds                 list synced feeds and whether they sync to cliamp",
		"  feed on|off <url>     include/exclude a feed in the cliamp podcast source",
		"  playlist              regenerate the podcasts.toml source from synced feeds",
		"  download [url]        download an episode and play it (feed url = latest episode)",
		"  downloads             list downloaded files",
		"  positions             list stored resume positions per episode",
		"  status                show configuration and sync state",
	}, "\n")
}

func cmdLogin(args []string) string {
	if len(args) > 0 && strings.TrimSpace(args[0]) != "" {
		storeSet("username", args[0])
		cfgCache = nil
	}
	if len(args) > 1 && strings.TrimSpace(args[1]) != "" {
		// keep password in plugin store for compatibility; config secret is preferred in v3 setup
		storeSet("password", args[1])
		_ = call("credentials.set", map[string]any{"key": "password", "value": args[1]}, nil)
		cfgCache = nil
	}
	_, msg := engineLogin()
	return msg
}

func cmdLogout() string {
	_ = call("credentials.delete", map[string]any{"key": "password"}, nil)
	return engineLogout()
}

func cmdSubscriptions() string {
	list := subsList()
	if len(list) == 0 {
		return "no subscriptions synced yet"
	}
	return strings.Join(list, "\n")
}

func cmdSubscribe(args []string) string {
	u := ""
	if len(args) > 0 {
		u = trim(args[0])
	}
	ok, msg := subsAdd(u)
	if ok && strings.Contains(msg, "subscribed locally") {
		metadataRefresh(u)
		_, _ = playlistWrite()
	}
	return msg
}

func cmdUnsubscribe(args []string) string {
	u := ""
	if len(args) > 0 {
		u = trim(args[0])
	}
	ok, msg := subsRemove(u)
	if ok && strings.Contains(msg, "unsubscribed locally") {
		metadataForget(u)
		_, _ = playlistWrite()
	}
	return msg
}

func cmdFeeds() string {
	urls := subsList()
	if len(urls) == 0 {
		return "no subscriptions synced yet"
	}
	lines := make([]string, 0, len(urls))
	for _, u := range urls {
		mark := "[off]"
		if playlistIsEnabled(u) {
			mark = "[on] "
		}
		lines = append(lines, mark+playlistTitleFor(u)+"  "+u)
	}
	return strings.Join(lines, "\n")
}

func cmdFeed(args []string) string {
	mode := ""
	urlStr := ""
	if len(args) > 0 {
		mode = args[0]
	}
	if len(args) > 1 {
		urlStr = trim(args[1])
	}
	if (mode != "on" && mode != "off") || urlStr == "" {
		return "usage: gpodder-sync feed on|off <feed-url>"
	}
	if !hasString(subsList(), urlStr) {
		return "not a synced subscription: " + urlStr
	}
	playlistSetEnabled(urlStr, mode == "on")
	_, msg := playlistWrite()
	if mode == "on" {
		return "enabled feed in cliamp; " + msg
	}
	return "disabled feed in cliamp; " + msg
}

func cmdDownload(args []string) string {
	u := ""
	if len(args) > 0 {
		u = trim(args[0])
	}
	if u == "" {
		if !trackIsStream() {
			return "usage: gpodder-sync download <episode-url|feed-url> (or play a stream first)"
		}
		u = trackPath()
	}
	feed := ""
	if hasString(subsList(), u) {
		feed = u
		body, ok := rssFetch(u)
		if !ok {
			return "could not fetch feed: " + u
		}
		eps := rssEnclosures(body)
		if len(eps) == 0 {
			return "no downloadable episodes found in " + u
		}
		u = eps[0]
	} else {
		feed = actionsFeedFor(u)
	}
	_, msg := downloadStart(u, feed)
	_ = logInfo(msg)
	return msg
}

func cmdDownloadCurrent() error {
	if !trackIsStream() {
		uiMessage("gpodder: current track is not a stream")
		return nil
	}
	u := trackPath()
	if u == "" {
		uiMessage("gpodder: no current track")
		return nil
	}
	_, msg := downloadStart(u, actionsFeedFor(u))
	uiMessage("gpodder: " + msg)
	_ = logInfo(msg)
	return nil
}

func cmdDownloads() string {
	dir := downloadBaseDir()
	var names []string
	if err := call("fs.listdir", map[string]any{"path": dir}, &names); err != nil {
		return "no downloads directory yet: " + dir
	}
	if len(names) == 0 {
		return "no downloads in " + dir
	}
	lines := make([]string, 0, len(names))
	for _, name := range names {
		lines = append(lines, filepath.Join(dir, name))
	}
	sort.Strings(lines)
	return strings.Join(lines, "\n")
}

func cmdPositions() string {
	stored := storeResume()
	if len(stored) == 0 {
		return "no episode positions stored yet"
	}
	lines := make([]string, 0, len(stored))
	for ep, pos := range stored {
		lines = append(lines, fmt.Sprintf("%vs / %vs %s", trimFloat(pos.Position), trimFloat(pos.Total), ep))
	}
	sort.Strings(lines)
	return strings.Join(lines, "\n")
}

func trimFloat(v float64) string {
	s := strconv.FormatFloat(v, 'f', 3, 64)
	s = strings.TrimRight(strings.TrimRight(s, "0"), ".")
	if s == "" {
		return "0"
	}
	return s
}

func cmdStatus() string {
	username := authUsername()
	if username == "" {
		username = "(not set)"
	}
	device := storeString("device_id")
	if device == "" {
		device = configGet("device_id")
	}
	if device == "" {
		device = "(none)"
	}
	return strings.Join([]string{
		"username: " + username,
		"server: " + apiBaseURL(),
		"device: " + device,
		"subscriptions: " + strconv.Itoa(len(subsList())),
		"feeds: " + strconv.Itoa(len(playlistEnabled())) + " enabled / " + strconv.Itoa(len(subsList())) + " synced",
		"sub_since: " + strconv.FormatInt(storeInt64("sub_since"), 10),
		"actions_since: " + strconv.FormatInt(storeInt64("actions_since"), 10),
		"pending_add: " + strconv.Itoa(len(storeStringSlice("pending_add"))),
		"pending_remove: " + strconv.Itoa(len(storeStringSlice("pending_remove"))),
		"pending_actions: " + strconv.Itoa(len(storeActionsQueue())),
		"download_dir: " + downloadBaseDir(),
		"runtime: wasm",
	}, "\n")
}
