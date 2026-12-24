package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// Regression tests for RAPPORT-REVUE-2.md.

func setVar[T any](t *testing.T, p *T, v T) {
	t.Helper()
	var prev = *p
	*p = v
	t.Cleanup(func() { *p = prev })
}

func testStore(t *testing.T) (*App, *DB) {
	t.Helper()
	var dir = t.TempDir()
	store, err := openDB(filepath.Join(dir, "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	var cfg Config
	configDefaults(&cfg)
	cfg.Server.DataDir = dir
	return &App{cfg: &cfg, db: store}, store
}

func dirNames(t *testing.T, dir string) string {
	t.Helper()
	es, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range es {
		out = append(out, e.Name())
	}
	return strings.Join(out, " ")
}

// ---------------- C1: long recordings keep their end -------------------------

func TestTransmuxSpillsToDiskWithoutLoss(t *testing.T) {
	var lumas []uint8
	for i := range 40 {
		lumas = append(lumas, uint8(20+5*i))
	}
	inRAM, ts := writeTestClip(t, t.TempDir(), lumas)
	want, err := os.ReadFile(inRAM)
	if err != nil {
		t.Fatal(err)
	}
	for _, ramCap := range []int64{0, 200} { // everything on disk, then RAM + disk
		setVar(t, &transmuxRAMCap, ramCap)
		var dir = t.TempDir()
		var out = filepath.Join(dir, "out.mp4")
		if err := transmuxTsSegmentsToMp4(context.Background(), []string{ts}, out); err != nil {
			t.Fatal(err)
		}
		if n, _, err := mp4VideoInfo(out); err != nil || n != len(lumas) {
			t.Fatalf("cap %d: %d frames (%v), want %d", ramCap, n, err, len(lumas))
		}
		if got, _ := os.ReadFile(out); !bytes.Equal(got, want) {
			t.Fatalf("cap %d: the clip differs from the one built in RAM", ramCap)
		}
		if names := dirNames(t, dir); names != "out.mp4" {
			t.Fatalf("cap %d: files left behind: %s", ramCap, names)
		}
	}
}

func TestTransmuxFailsInsteadOfTruncating(t *testing.T) {
	_, ts := writeTestClip(t, t.TempDir(), []uint8{40, 80, 120, 160})
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	for name, tc := range map[string]struct {
		ctx context.Context
		max int64
	}{
		"too large": {context.Background(), 50},
		"ctx done":  {canceled, transmuxMaxPayload},
	} {
		t.Run(name, func(t *testing.T) {
			setVar(t, &transmuxMaxPayload, tc.max)
			setVar(t, &transmuxRAMCap, 0)
			var dir = t.TempDir()
			if err := transmuxTsSegmentsToMp4(tc.ctx, []string{ts}, filepath.Join(dir, "out.mp4")); err == nil {
				t.Fatal("incomplete clip reported as a success")
			}
			if names := dirNames(t, dir); names != "" {
				t.Fatalf("files left behind: %s", names)
			}
		})
	}
}

// A recording that cannot be converted in full (or in time, at shutdown) is
// kept as captured, listed, and survives the startup cleanup.
func TestManualRecordKeepsFootageWhenNotConverted(t *testing.T) {
	withToggles(t, func() {
		setS3UploadEnabled(false)
		app, store := testStore(t)
		app.cfg.Cameras = []CameraCfg{{Name: "c", Enabled: true}}
		var dir = filepath.Join(app.cfg.Server.DataDir, "manual", "cam0")
		if err := os.MkdirAll(dir, 0o750); err != nil {
			t.Fatal(err)
		}
		_, ts := writeTestClip(t, t.TempDir(), []uint8{40, 80, 120, 160})
		want, _ := os.ReadFile(ts)
		var dest = filepath.Join(dir, "x-manual.mp4")
		if err := os.WriteFile(dest+".ts", want, 0o640); err != nil {
			t.Fatal(err)
		}
		var done = make(chan struct{})
		close(done)
		manualRecMtx.Lock()
		manualRecMap["cam0"] = &manualRecState{cancel: func() {}, dest: dest, tmp: dest + ".ts", start: time.Now().Unix() - 5, id: "m1", done: done}
		manualRecMtx.Unlock()
		stopAllManualRecords(app, time.Nanosecond) // no time to convert
		var d *Detection
		for range 500 { // stopAllManualRecords does not wait past its timeout
			if d, _ = getDetection(store, "m1"); d != nil {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if d == nil || !strings.HasSuffix(d.clipPath, "x-manual.ts") {
			t.Fatalf("recording not listed as .ts: %+v", d)
		}
		cleanupManualTemps(app)
		if got, _ := os.ReadFile(d.clipPath); !bytes.Equal(got, want) {
			t.Fatal("footage lost")
		}
	})
}

// ---------------- C2: a retention pass removes everything expired ------------

func TestPrunePassDrainsBacklog(t *testing.T) {
	setVar(t, &pruneBatch, 10)
	app, store := testStore(t)
	app.cfg.Server.RetentionDays = 7
	app.cfg.Record.RetentionByType = map[string]int{"motion": 3}
	var add = func(n int, dtype string, ageDays int, locked int) {
		t.Helper()
		for range n {
			var end = time.Now().Add(-time.Duration(ageDays) * 24 * time.Hour).Unix()
			var d = Detection{id: newID(), cameraID: "cam0", camName: "c", detType: dtype, startedAt: end - 10, endedAt: end}
			if err := dbInsertDetection(store, &d); err != nil {
				t.Fatal(err)
			}
			if locked == 1 {
				if err := dbSetLocked(store, d.id, true); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	add(35, "person", 8, 0)
	add(35, "motion", 4, 0)
	add(12, "person", 8, 1) // locked, more than one batch
	add(3, "person", 1, 0)
	var expired = func() int64 {
		return dbCount(store, "SELECT COUNT(*) FROM detections WHERE COALESCE(locked,0)=0 AND ended_at < strftime('%s','now')-2*86400")
	}

	// Out of time: says so, so that the loop resumes soon.
	var prev = pruneMaxDuration
	setVar(t, &pruneMaxDuration, -time.Second)
	if !pruneOnce(app) || expired() != 70 {
		t.Fatalf("out-of-time pass not reported (%d expired left)", expired())
	}
	pruneMaxDuration = prev

	if pruneOnce(app) {
		t.Fatal("pass reported as unfinished")
	}
	if n := expired(); n != 0 {
		t.Fatalf("%d expired recordings left after a pass", n)
	}
	if n := dbCount(store, "SELECT COUNT(*) FROM detections"); n != 15 {
		t.Fatalf("%d recordings left, want 12 locked + 3 recent", n)
	}
}

func TestPrunePassStopsWhenRowsCannotBeDeleted(t *testing.T) {
	setVar(t, &pruneBatch, 1)
	app, store := testStore(t)
	app.cfg.Server.RetentionDays = 7
	if err := dbInsertDetection(store, &Detection{id: "d1", cameraID: "cam0", camName: "c", detType: "motion", startedAt: 1, endedAt: 2}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec("CREATE TRIGGER no_delete BEFORE DELETE ON detections BEGIN SELECT RAISE(ABORT, 'nope'); END"); err != nil {
		t.Fatal(err)
	}
	var done = make(chan bool)
	go func() { done <- pruneOnce(app) }()
	select {
	case more := <-done:
		if more {
			t.Fatal("a failing deletion must wait for the daily pass")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("prune loops forever on a row it cannot delete")
	}
}

// ---------------- C3: the default storage class works on every server --------

func TestS3StorageClass(t *testing.T) {
	withToggles(t, func() {
		setS3UploadEnabled(true)
		// Same rule and answer as MinIO.
		var got = make(chan string, 1)
		var srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			var class = r.Header.Get("X-Amz-Storage-Class")
			got <- class
			if class != "" && class != "STANDARD" && class != "REDUCED_REDUNDANCY" {
				w.WriteHeader(400)
				_, _ = io.WriteString(w, "<Error><Code>InvalidStorageClass</Code><Message>Invalid storage class.</Message></Error>")
				return
			}
			w.Header().Set("ETag", `"0"`)
		}))
		defer srv.Close()
		var put = func(class string) error {
			var cfg Config
			configDefaults(&cfg)
			cfg.Storage.S3.Endpoint, cfg.Storage.S3.Bucket = srv.URL, "bucket"
			cfg.Storage.S3.AccessKey, cfg.Storage.S3.SecretKey = "k", "s"
			if class != "" {
				cfg.Storage.S3.StorageClass = class
			}
			return s3PutObject(&App{cfg: &cfg}, "k", strings.NewReader("data"), 4, "video/mp4")
		}
		if err := put(""); err != nil {
			t.Fatalf("upload with the default storage class: %v", err)
		}
		if class := <-got; class != "" {
			t.Fatalf("default sends storage class %q", class)
		}
		if err := put("ONEZONE_IA"); err == nil || !strings.Contains(err.Error(), "storage.s3.storage_class") {
			t.Fatalf("no hint about the setting: %v", err)
		}
		if class := <-got; class != "ONEZONE_IA" {
			t.Fatalf("configured class not sent, got %q", class)
		}
	})
}

// ---------------- C4: PullPoint subscriptions are renewed or replaced --------

// fakePullCam is a camera whose PullPoint subscriptions last `life` and which
// refuses the webhook.
type fakePullCam struct {
	mu       sync.Mutex
	life     time.Duration
	canRenew bool
	end      time.Time
	renewed  int
	missed   int // pulls on an expired subscription
}

func (c *fakePullCam) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	var body, self = string(raw), "http://" + r.Host + "/onvif/service"
	c.mu.Lock()
	defer c.mu.Unlock()
	// The camera's clock is wrong: only its own time differences are usable.
	var stamp = func(t time.Time) string { return t.UTC().Add(-1000 * time.Hour).Format("2006-01-02T15:04:05.000Z") }
	var times = func(ns string) string {
		return fmt.Sprintf("<%s:CurrentTime>%s</%s:CurrentTime><%s:TerminationTime>%s</%s:TerminationTime>", ns, stamp(time.Now()), ns, ns, stamp(c.end), ns)
	}
	var fault = func(reason string) {
		w.WriteHeader(400)
		_, _ = io.WriteString(w, "<s:Fault>"+reason+"</s:Fault>")
	}
	var alive = time.Now().Before(c.end)
	switch {
	case strings.Contains(body, "GetCapabilities"):
		_, _ = io.WriteString(w, "<Capabilities><Media><XAddr>"+self+"</XAddr></Media><Events><XAddr>"+self+"</XAddr></Events></Capabilities>")
	case strings.Contains(body, "GetProfiles"):
		_, _ = io.WriteString(w, `<Profiles token="p0"></Profiles>`)
	case strings.Contains(body, "CreatePullPointSubscription"):
		c.end = time.Now().Add(c.life)
		_, _ = io.WriteString(w, "<tev:CreatePullPointSubscriptionResponse><tev:SubscriptionReference><wsa:Address>"+self+"/sub</wsa:Address></tev:SubscriptionReference>"+times("wsnt")+"</tev:CreatePullPointSubscriptionResponse>")
	case strings.Contains(body, "wsnt:Renew"):
		if !c.canRenew || !alive {
			fault("action not supported")
			return
		}
		c.renewed++
		c.end = time.Now().Add(c.life)
		_, _ = io.WriteString(w, "<wsnt:RenewResponse>"+times("wsnt")+"</wsnt:RenewResponse>")
	case strings.Contains(body, "PullMessages"):
		if !alive {
			c.missed++
			fault("subscription expired")
			return
		}
		time.Sleep(20 * time.Millisecond)
		_, _ = io.WriteString(w, "<tev:PullMessagesResponse>"+times("tev")+"</tev:PullMessagesResponse>")
	default:
		fault("webhook not supported")
	}
}

func (c *fakePullCam) start(t *testing.T) *CameraCfg {
	t.Helper()
	var srv = httptest.NewServer(c)
	t.Cleanup(srv.Close)
	return &CameraCfg{Name: "pull-cam", Enabled: true, Onvif: OnvifCfg{Url: srv.URL + "/onvif/service", Username: "u", Password: "p"}}
}

func TestPullPointSubscriptionIsRenewed(t *testing.T) {
	setVar(t, &onvifPullPause, 10*time.Millisecond)
	var fake = &fakePullCam{life: 3 * time.Second, canRenew: true}
	var cam = fake.start(t)
	sub, err := onvifEventSubscribe(cam)
	if err != nil {
		t.Fatal(err)
	}
	if left := time.Until(sub.expires); left < 2*time.Second || left > 3500*time.Millisecond {
		t.Fatalf("subscription end misread: in %s, want 3s", left)
	}
	var lost = make(chan error, 1)
	var cfg Config
	configDefaults(&cfg)
	go func() { _, err := onvifPullLoop(&App{cfg: &cfg}, cam, "cam90", sub, time.Minute); lost <- err }()
	select {
	case err := <-lost:
		t.Fatalf("subscription lost: %v", err)
	case <-time.After(4500 * time.Millisecond): // 1.5 lifetimes
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if fake.renewed < 1 || fake.missed != 0 {
		t.Fatalf("renewed %d times, %d pulls missed", fake.renewed, fake.missed)
	}
	fake.end = time.Time{} // let the loop end
}

func TestPullPointExpiredSubscriptionIsReplaced(t *testing.T) {
	setVar(t, &onvifPullPause, 10*time.Millisecond)
	var fake = &fakePullCam{life: 300 * time.Millisecond}
	var cam = fake.start(t)
	sub, err := onvifEventSubscribe(cam)
	if err != nil {
		t.Fatal(err)
	}
	var cfg Config
	configDefaults(&cfg)
	var app = &App{cfg: &cfg}
	// Known end: given up at the first fault past it, whatever the grace.
	var t0 = time.Now()
	worked, err := onvifPullLoop(app, cam, "cam91", sub, time.Hour)
	if !errors.Is(err, errPullFault) || !worked || time.Since(t0) > 5*time.Second {
		t.Fatalf("worked=%v err=%v after %s", worked, err, time.Since(t0))
	}
	// Unknown end: given up after the grace, not at the first fault (some
	// cameras fault when there are no events).
	t0 = time.Now()
	worked, err = onvifPullLoop(app, cam, "cam91", &pullSub{uri: sub.uri}, 200*time.Millisecond)
	if took := time.Since(t0); !errors.Is(err, errPullFault) || worked || took < 200*time.Millisecond || took > 5*time.Second {
		t.Fatalf("worked=%v err=%v after %s", worked, err, took)
	}
}

// onvifEventActive returns the first state of a body, for single-message tests.
func onvifEventActive(raw []byte) (string, bool) {
	for _, n := range onvifNotifications(raw) {
		return n.dtype, n.active
	}
	return "", false
}

// ---------------- C5: grouped ONVIF messages ------------------------------

func onvifMessages(msgs ...string) []byte {
	var b strings.Builder
	b.WriteString(`<s:Envelope><s:Body><tev:PullMessagesResponse>`)
	for _, m := range msgs {
		topic, item, _ := strings.Cut(m, " ")
		name, value, _ := strings.Cut(item, "=")
		b.WriteString(`<wsnt:NotificationMessage><wsnt:Topic>` + topic + `</wsnt:Topic><wsnt:Message><tt:Message><tt:Data><tt:SimpleItem Name="` + name + `" Value="` + value + `"/></tt:Data></tt:Message></wsnt:Message></wsnt:NotificationMessage>`)
	}
	b.WriteString(`</tev:PullMessagesResponse></s:Body></s:Envelope>`)
	return []byte(b.String())
}

func TestOnvifGroupedMessages(t *testing.T) {
	const person, motion = "tns1:RuleEngine/PeopleDetector/People IsPeople", "tns1:RuleEngine/CellMotionDetector/Motion IsMotion"
	for i, c := range []struct {
		name    string
		msgs    []string
		started []string
		active  bool
	}{
		{"person starts, motion ends", []string{person + "=true", motion + "=false"}, []string{"person"}, true},
		{"motion starts and ends", []string{motion + "=true", motion + "=false"}, []string{"motion"}, false},
		{"both start", []string{motion + "=true", person + "=true", motion + "=true"}, []string{"motion", "person"}, true},
		{"unrelated", []string{motion + "=true", "tns1:Device/Trigger/Relay LogicalState=false"}, []string{"motion"}, true},
		{"empty", nil, nil, false},
	} {
		var cam = fmt.Sprintf("grouped%d", i)
		if got := onvifApplyNotifications(cam, onvifMessages(c.msgs...)); !slices.Equal(got, c.started) || camIsActive(cam) != c.active {
			t.Errorf("%s: started %v active %v, want %v %v", c.name, got, camIsActive(cam), c.started, c.active)
		}
	}
	// An empty response (no event for a while) does not end what is going on.
	onvifApplyNotifications("groupedA", onvifMessages(motion+"=true"))
	onvifApplyNotifications("groupedA", onvifMessages())
	if !camIsActive("groupedA") {
		t.Error("an empty response ended the detection")
	}
	// A firmware that never sends the end of a person event: the end of the
	// motion ends it, or the camera would stay active for good.
	var now = time.Now()
	onvifTrackActive("groupedB", onvifNotif{"person", true}, now)
	onvifTrackActive("groupedB", onvifNotif{"motion", true}, now)
	onvifTrackActive("groupedB", onvifNotif{"motion", false}, now.Add(onvifActiveGrace+time.Second))
	if camIsActive("groupedB") {
		t.Error("camera stuck active")
	}
}

// ---------------- C6: vision/llm master switch ----------------------------

func TestMasterToggleSurvivesYAMLOff(t *testing.T) {
	var app, _ = testStore(t)
	setVar(t, &appDB, app.db)
	var on bool
	var set = func(b bool) { on = b; persistToggle("probe", b) }
	var boot = func(enabled bool) bool { on = false; initMasterToggle("probe", enabled, set); return on }
	if !boot(true) || boot(false) || !boot(true) {
		t.Fatal("feature still off after enabling it again in config.yaml")
	}
	set(false) // the user's own choice does stay
	if boot(true) {
		t.Fatal("user's OFF lost")
	}
}

// ---------------- C8: shutdown with open tabs -----------------------------

func TestShutdownDoesNotWaitForOpenTabs(t *testing.T) {
	var app, _ = testStore(t)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	app.cfg.Server.Host, app.cfg.Server.Port = "127.0.0.1", l.Addr().(*net.TCPAddr).Port
	app.cfg.Server.Auth.Disabled, app.cfg.Server.Auth.Password = true, ""
	_ = l.Close()
	// Live view: a fake go2rtc whose stream never ends.
	var streaming = make(chan struct{})
	var relay = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
		w.(http.Flusher).Flush()
		close(streaming)
		<-r.Context().Done()
	}))
	defer relay.Close()
	app.cfg.Stream.Port = relay.Listener.Addr().(*net.TCPAddr).Port
	app.cfg.Cameras = []CameraCfg{{Name: "front", Enabled: true}}
	setVar(t, &streamProxy, nil)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var done = make(chan error, 1)
	go func() { done <- serve(app, ctx) }()
	var base = "http://127.0.0.1:" + strconv.Itoa(app.cfg.Server.Port)
	for _, path := range []string{"/api/events", "/stream/stream.mp4?src=cam0"} {
		var resp *http.Response
		for range 50 {
			if resp, err = http.Get(base + path); err == nil {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		if err != nil || resp.StatusCode != 200 {
			t.Fatalf("%s: %v %v", path, resp, err)
		}
		defer resp.Body.Close()
	}
	<-streaming
	var t0 = time.Now()
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if took := time.Since(t0); took > 2*time.Second {
		t.Fatalf("shutdown took %s with two open streams", took)
	}
}

// ---------------- C9: password attempts -----------------------------------

func TestAuthLimitBlocksTheRightPassword(t *testing.T) {
	var app, _ = testStore(t)
	app.cfg.Server.Auth.Username, app.cfg.Server.Auth.Password = "admin", "right"
	setVar(t, &authFailMap, map[string]authFailEntry{})
	var try = func(ip, pass string) int {
		var r = httptest.NewRequest("GET", "/api/status", nil)
		r.RemoteAddr = ip + ":1"
		if pass != "" {
			r.SetBasicAuth("admin", pass)
		}
		var w = httptest.NewRecorder()
		if authOK(app, w, r) {
			return 200
		}
		return w.Code
	}
	// A tab left open with an old password repeats the same mistake.
	for range 50 {
		if c := try("10.0.0.1", "old"); c != 401 {
			t.Fatalf("repeated old password: %d", c)
		}
	}
	if c := try("10.0.0.1", "right"); c != 200 {
		t.Fatalf("user locked out by an old tab: %d", c)
	}
	for i := range authMaxFailures {
		if c := try("10.0.0.2", fmt.Sprint("guess", i)); c != 401 {
			t.Fatalf("guess %d: %d", i, c)
		}
	}
	if c := try("10.0.0.2", "right"); c != 429 {
		t.Fatalf("right password during a password search: %d, want 429", c)
	}
	if c := try("10.0.0.2", ""); c != 401 { // healthcheck, first page load
		t.Fatalf("no credentials: %d, want 401", c)
	}
	if c := try("10.0.0.1", "right"); c != 200 {
		t.Fatalf("other address blocked too: %d", c)
	}
	var e = authFailMap["10.0.0.2"]
	e.since = e.since.Add(-61 * time.Second)
	authFailMap["10.0.0.2"] = e
	if c := try("10.0.0.2", "right"); c != 200 {
		t.Fatalf("still blocked after a minute: %d", c)
	}
}

// ---------------- C10: alert when YOLO is down ----------------------------

func TestPushDoesNotWaitForDeadVision(t *testing.T) {
	var app, _ = testStore(t)
	app.cfg.Vision.Enabled, app.cfg.Vision.URL, app.cfg.Vision.TimeoutS = true, "http://127.0.0.1:1", 10
	initVision(&app.cfg.Vision, true)
	t.Cleanup(func() { initVision(&app.cfg.Vision, false); visionNoteSuccess() })
	var cands []snapCandidate
	for i := range 3 {
		var p = filepath.Join(t.TempDir(), "s.jpg")
		if err := os.WriteFile(p, snapshotJpg(), 0o600); err != nil {
			t.Fatal(err)
		}
		cands = append(cands, snapCandidate{index: i, path: p})
	}
	var t0 = time.Now()
	var got = visionResultsForPush(app, &Detection{id: "x"}, cands)
	if took := time.Since(t0); len(got) != 0 || took > 2*time.Second {
		t.Fatalf("%d results after %s", len(got), took)
	}
}

// ---------------- locked recordings, single recording ---------------------

func TestDeleteAllKeepsLockedRecordings(t *testing.T) {
	var app, _ = testStore(t)
	app.cfg.Server.Auth.Disabled, app.cfg.Server.Auth.Password = true, ""
	var clip = map[string]string{}
	for _, id := range []string{"free1", "kept", "free2"} {
		clip[id] = filepath.Join(app.cfg.Server.DataDir, "detections", id+".mp4")
		_ = os.MkdirAll(filepath.Dir(clip[id]), 0o750)
		if err := os.WriteFile(clip[id], []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := dbInsertDetection(app.db, &Detection{id: id, cameraID: "cam0", detType: "motion", startedAt: 1, endedAt: 2, clipPath: clip[id]}); err != nil {
			t.Fatal(err)
		}
		if err := dbAddVisionOverride(app.db, id, 1, "car"); err != nil {
			t.Fatal(err)
		}
	}
	if err := dbSetLocked(app.db, "kept", true); err != nil {
		t.Fatal(err)
	}
	var do = func(method, path string) *httptest.ResponseRecorder {
		var w = httptest.NewRecorder()
		handle(app, w, httptest.NewRequest(method, path, nil))
		return w
	}
	if w := do("DELETE", "/api/detections"); w.Code != 200 || !strings.Contains(w.Body.String(), `"removed":2,"kept_locked":1`) {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	for id, p := range clip {
		if _, err := os.Stat(p); (err == nil) != (id == "kept") {
			t.Errorf("clip of %s: %v", id, err)
		}
	}
	if n := dbCount(app.db, "SELECT COUNT(*) FROM vision_overrides"); n != 1 {
		t.Errorf("%d vision overrides left, want the locked one's", n)
	}
	if w := do("GET", "/api/detections/kept"); w.Code != 200 || !strings.Contains(w.Body.String(), `"id":"kept"`) {
		t.Errorf("single recording: %d %s", w.Code, w.Body)
	}
	if w := do("GET", "/api/detections/free1"); w.Code != 404 {
		t.Errorf("deleted recording: %d", w.Code)
	}
}

// ---------------- S3 uploads ----------------------------------------------

func s3TestApp(t *testing.T, h http.HandlerFunc) *App {
	var app, _ = testStore(t)
	var srv = httptest.NewUnstartedServer(h)
	// Small, or the kernel takes a whole clip at once and the test server's pace
	// does not show.
	srv.Config.ConnState = func(c net.Conn, s http.ConnState) {
		if s == http.StateNew {
			_ = c.(*net.TCPConn).SetReadBuffer(64 << 10)
		}
	}
	srv.Start()
	t.Cleanup(srv.CloseClientConnections)
	app.cfg.Storage.S3 = S3Cfg{Endpoint: srv.URL, Bucket: "clips", Region: "us-east-1", AccessKey: "k", SecretKey: "s"}
	setVar(t, &s3On, true)
	return app
}

// An upload may last as long as it moves; one that hangs is given up.
func TestS3UploadStall(t *testing.T) {
	setVar(t, &s3StallTimeout, 2*time.Second)
	var f = filepath.Join(t.TempDir(), "clip.mp4")
	if err := os.WriteFile(f, make([]byte, 15<<20), 0o600); err != nil {
		t.Fatal(err)
	}
	var app = s3TestApp(t, func(w http.ResponseWriter, r *http.Request) {
		var buf = make([]byte, 1<<20)
		for { // 3 s in all, never long without reading
			if _, err := io.ReadFull(r.Body, buf); err != nil {
				break
			}
			time.Sleep(200 * time.Millisecond)
		}
		w.Header().Set("ETag", `"x"`)
	})
	var t0 = time.Now()
	if err := s3PutFile(app, "detections/clip.mp4", f, "video/mp4"); err != nil {
		t.Fatalf("slow upload failed after %s: %v", time.Since(t0), err)
	}
	if took := time.Since(t0); took < s3StallTimeout {
		t.Fatalf("upload took %s: too fast to prove anything", took)
	}
	app = s3TestApp(t, func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() })
	t0 = time.Now()
	if err := s3PutFile(app, "detections/clip.mp4", f, "video/mp4"); !errors.Is(err, errS3Stalled) {
		t.Fatalf("hung upload: %v", err)
	}
	if took := time.Since(t0); took > 5*time.Second {
		t.Fatalf("hung upload given up after %s", took)
	}
}

// The request that saves a recording does not wait for its upload, and the
// objects of a recording deleted during its upload do not stay in the bucket.
func TestS3UploadInBackground(t *testing.T) {
	var release = make(chan struct{})
	var deleted = make(chan string, 4)
	var app = s3TestApp(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case "PUT":
			_, _ = io.Copy(io.Discard, r.Body)
			<-release
			w.Header().Set("ETag", `"x"`)
		case "DELETE":
			deleted <- r.URL.Path
			w.WriteHeader(204)
		}
	})
	var clip = filepath.Join(app.cfg.Server.DataDir, "manual", "cam0", "a.mp4")
	_ = os.MkdirAll(filepath.Dir(clip), 0o750)
	if err := os.WriteFile(clip, []byte("clip"), 0o600); err != nil {
		t.Fatal(err)
	}
	var d = Detection{id: "up", cameraID: "cam0", detType: "manual-video", clipPath: clip, s3Expected: 1}
	if err := dbInsertDetection(app.db, &d); err != nil {
		t.Fatal(err)
	}
	var t0 = time.Now()
	s3UploadNew(app, d)
	if took := time.Since(t0); took > 200*time.Millisecond {
		t.Fatalf("caller held for %s", took)
	}
	for range 100 {
		if s3IsUploading("up") {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !s3IsUploading("up") {
		t.Fatal("upload not started")
	}
	if err := dbDeleteDetectionRows(app.db, "up"); err != nil {
		t.Fatal(err)
	}
	close(release)
	select {
	case p := <-deleted:
		if p != "/clips/manual/cam0/a.mp4" {
			t.Fatalf("deleted %s", p)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("uploaded object left behind")
	}
}

// ---------------- live view from a foreign page ---------------------------

func TestCrossSiteWebSocketRefused(t *testing.T) {
	for _, c := range []struct {
		host, origin, site, upgrade string
		ok                          bool
	}{
		{"nvr.lan:8971", "http://nvr.lan:8971", "", "websocket", true},
		{"nvr.lan", "http://nvr.lan:8080", "", "websocket", true},                   // proxy that drops the port
		{"127.0.0.1:8971", "https://nvr.example", "same-origin", "websocket", true}, // proxy that changes Host
		{"nvr.lan:8971", "", "", "websocket", true},                                 // not a browser
		{"nvr.lan:8971", "http://evil.example", "", "websocket", false},
		{"nvr.lan", "http://evil.example", "", "websocket", false},
		{"nvr.lan:8971", "https://evil.example", "cross-site", "websocket", false},
		{"nvr.lan:8971", "http://evil.example", "", "", true}, // plain GET: unreadable by that page
	} {
		var r = httptest.NewRequest("GET", "/stream/ws?src=cam0", nil)
		r.Host = c.host
		for k, v := range map[string]string{"Origin": c.origin, "Sec-Fetch-Site": c.site, "Upgrade": c.upgrade} {
			if v != "" {
				r.Header.Set(k, v)
			}
		}
		setVar(t, &streamProxy, nil) // 502 once the request is let through
		var w = httptest.NewRecorder()
		if handleStream(w, r); (w.Code != 403) != c.ok {
			t.Errorf("%+v: got %d", c, w.Code)
		}
	}
}
