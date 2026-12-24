package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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
