package main

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// ---------------- B1/B11: Tapo Is* end-events and exact topic typing --------

func onvifNotifyXML(topic, sourceItems, dataItems string) []byte {
	return []byte(`<s:Envelope><s:Body><tev:Notify><wsnt:Message>` +
		`<wsnt:Topic>` + topic + `</wsnt:Topic>` +
		`<tt:Message><tt:Source>` + sourceItems + `</tt:Source>` +
		`<tt:Data>` + dataItems + `</tt:Data></tt:Message>` +
		`</wsnt:Message></tev:Notify></s:Body></s:Envelope>`)
}

func TestOnvifSmartDetectorEndEventsAreInactive(t *testing.T) {
	var cases = []struct {
		topic, item, dtype string
	}{
		{"tns1:RuleEngine/CellMotionDetector/Motion", "IsMotion", "motion"},
		{"tns1:RuleEngine/PeopleDetector/People", "IsPeople", "person"},
		{"tns1:RuleEngine/TPSmartEventDetector/TPSmartEvent", "IsVehicle", "vehicle"},
		{"tns1:RuleEngine/TPSmartEventDetector/TPSmartEvent", "IsPet", "pet"},
	}
	for _, tc := range cases {
		var item = `<tt:SimpleItem Name="` + tc.item + `" Value="false"/>`
		var raw = onvifNotifyXML(tc.topic, "", item)
		if dtype, active := onvifEventActive(raw); dtype != tc.dtype || active {
			t.Errorf("%s=false: got dtype=%q active=%v, want %q/false", tc.item, dtype, active, tc.dtype)
		}
		item = `<tt:SimpleItem Name="` + tc.item + `" Value="true"/>`
		if dtype, active := onvifEventActive(onvifNotifyXML(tc.topic, "", item)); dtype != tc.dtype || !active {
			t.Errorf("%s=true: got dtype=%q active=%v, want %q/true", tc.item, dtype, active, tc.dtype)
		}
	}
}

// A rule/token in <tt:Source> must not type or activate the event: only
// <tt:Data> describes the state.
func TestOnvifEventIgnoresSourceItems(t *testing.T) {
	var source = `<tt:SimpleItem Name="Rule" Value="PeopleDetector"/>` +
		`<tt:SimpleItem Name="State" Value="true"/>`
	var raw = onvifNotifyXML(
		"tns1:RuleEngine/MyRuleDetector/PeopleDetect",
		source,
		`<tt:SimpleItem Name="IsPeople" Value="false"/>`)
	if dtype, active := onvifEventActive(raw); dtype != "person" || active {
		t.Fatalf("source item leaked into event state: dtype=%q active=%v", dtype, active)
	}
}

// One TPSmartEvent message carrying several Is* items: the true one decides
// both the state and the type, whatever the item order.
func TestOnvifSmartEventMixedItems(t *testing.T) {
	var raw = onvifNotifyXML("tns1:RuleEngine/TPSmartEventDetector/TPSmartEvent", "",
		`<tt:SimpleItem Name="IsPeople" Value="false"/>`+
			`<tt:SimpleItem Name="IsVehicle" Value="true"/>`)
	if dtype, active := onvifEventActive(raw); dtype != "vehicle" || !active {
		t.Fatalf("mixed Is* items: got dtype=%q active=%v, want vehicle/true", dtype, active)
	}
}

func TestOnvifTopicTypeWordBoundaries(t *testing.T) {
	var cases = map[string]string{
		"tns1:Monitoring/GeoLocation":   "",
		"tns1:Monitoring/Watchdog":      "",
		"tns1:Device/BusyState":         "",
		"tns1:Device/EncryptionStatus":  "",
		"tns1:RuleEngine/RegionEnter":   "motion",
		"tns1:RuleEngine/LineCross":     "motion",
		"tns1:RuleEngine/BabyCry":       "other",
		"tns1:RuleEngine/PersonDetect":  "person",
		"tns1:RuleEngine/VehicleDetect": "vehicle",
		"tns1:RuleEngine/AnimalsInside": "pet",
	}
	for topic, want := range cases {
		if got := onvifTopicType(topic); got != want {
			t.Errorf("onvifTopicType(%q) = %q, want %q", topic, got, want)
		}
	}
}

// ---------------- B2: per-type retention can be LONGER than global ----------

func TestRetentionByTypeLongerThanGlobal(t *testing.T) {
	store, err := openDB(filepath.Join(t.TempDir(), "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	var cfg Config
	configDefaults(&cfg)
	cfg.Server.DataDir = t.TempDir()
	cfg.Server.RetentionDays = 7
	cfg.Record.RetentionByType = map[string]int{"person": 30}
	var app = &App{cfg: &cfg, db: store}
	var now = time.Now().Unix()
	for _, tc := range []struct {
		id, dtype string
		ageDays   int
	}{
		{"person-10d", "person", 10},
		{"motion-8d", "motion", 8},
	} {
		var d = Detection{id: tc.id, cameraID: "cam0", camName: "c", detType: tc.dtype, startedAt: now - int64(tc.ageDays)*24*3600, endedAt: now - int64(tc.ageDays)*24*3600 + 10}
		if err := dbInsertDetection(store, &d); err != nil {
			t.Fatal(err)
		}
	}
	pruneOnce(app)
	if got, _ := getDetection(store, "person-10d"); got == nil {
		t.Fatal("person retention_by_type=30 deleted by the 7-day global pass")
	}
	if got, _ := getDetection(store, "motion-8d"); got != nil {
		t.Fatal("motion older than the global retention was kept")
	}
}

// ---------------- B3/B8/B13: startup validation -----------------------------

func writeReviewConfig(t *testing.T, body string) string {
	t.Helper()
	var path = filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestEmptyPasswordRefusesStartup(t *testing.T) {
	var path = writeReviewConfig(t, "server:\n  data_dir: "+filepath.Join(t.TempDir(), "data")+"\n  auth:\n    username: admin\n    password: \"\"\n")
	if _, err := loadConfig(path); err == nil {
		t.Fatal("empty password without auth.disabled must refuse to start")
	}
	path = writeReviewConfig(t, "server:\n  data_dir: "+filepath.Join(t.TempDir(), "data")+"\n  auth:\n    username: admin\n    password: \"\"\n    disabled: true\n")
	if _, err := loadConfig(path); err != nil {
		t.Fatalf("explicit auth.disabled=true must allow an open UI: %v", err)
	}
}

func TestDangerousDataDirRefusesStartup(t *testing.T) {
	var path = writeReviewConfig(t, "server:\n  data_dir: /tmp\n  auth:\n    password: strong-password\n")
	if _, err := loadConfig(path); err == nil {
		t.Fatal("data_dir=/tmp must refuse to start")
	}
}

func TestRecordModeIsValidated(t *testing.T) {
	var path = writeReviewConfig(t, "server:\n  data_dir: "+filepath.Join(t.TempDir(), "data")+"\n  auth:\n    password: strong-password\nrecord:\n  mode: buffered\n")
	var cfg, err = loadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Record.Mode != "buffer" {
		t.Fatalf("record.mode typo silently selected %q, want buffer", cfg.Record.Mode)
	}
}

// ---------------- B4: a failed S3 file keeps the row pending ----------------

func TestS3FailureResetsUploadedFlag(t *testing.T) {
	withToggles(t, func() {
		store, err := openDB(filepath.Join(t.TempDir(), "db.sqlite"))
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()
		var cfg Config
		configDefaults(&cfg)
		cfg.Server.DataDir = t.TempDir()
		var app = &App{cfg: &cfg, db: store}
		var snap = filepath.Join(t.TempDir(), "a.jpg")
		if err := os.WriteFile(snap, []byte{0xff, 0xd8, 0xff, 0xd9}, 0o640); err != nil {
			t.Fatal(err)
		}
		var d = Detection{id: "s3fail", cameraID: "cam0", camName: "c", detType: "motion", snapshotPath: snap, s3Expected: 1}
		if err := dbInsertDetection(store, &d); err != nil {
			t.Fatal(err)
		}
		if err := dbSetUploaded(store, d.id); err != nil {
			t.Fatal(err)
		}
		setS3UploadEnabled(false)
		if s3RetryOne(app, &d) {
			t.Fatal("upload reported success while S3 is disabled")
		}
		got, err := getDetection(store, d.id)
		if err != nil || got == nil {
			t.Fatalf("row lookup: %v", err)
		}
		if got.uploaded != 0 {
			t.Fatal("failed upload left uploaded=1: the hourly retry would never retry it")
		}
	})
}

// ---------------- B6: persisted toggles and camera tuning -------------------

func TestRuntimeTogglePersistence(t *testing.T) {
	store, err := openDB(filepath.Join(t.TempDir(), "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := dbSetRuntimeBool(store, "recording", false); err != nil {
		t.Fatal(err)
	}
	if v, ok := dbGetRuntimeBool(store, "recording"); !ok || v {
		t.Fatalf("persisted recording toggle = %v/%v, want false/true", v, ok)
	}
	// The setter must write through to the DB.
	var oldDB = appDB
	appDB = store
	defer func() {
		appDB = oldDB
		setRecordingEnabled(true)
	}()
	setRecordingEnabled(false)
	if v, ok := dbGetRuntimeBool(store, "recording"); !ok || v {
		t.Fatalf("setRecordingEnabled did not persist false: %v/%v", v, ok)
	}
}

func TestCameraOverridePersistence(t *testing.T) {
	store, err := openDB(filepath.Join(t.TempDir(), "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	var cfg Config
	configDefaults(&cfg)
	cfg.Cameras = []CameraCfg{{Name: "front", Enabled: true}}
	var app = &App{cfg: &cfg, db: store}
	t.Cleanup(func() {
		camOverrideMtx.Lock()
		delete(debounceOverride, "cam0")
		delete(holdOverride, "cam0")
		camOverrideMtx.Unlock()
	})
	// The overrides are made against this YAML baseline.
	cfg.Cameras[0].DetectionSource = "onvif"
	var baseline = camBaselineSig(&cfg, &cfg.Cameras[0])
	if err := dbSaveCameraOverride(store, "cam0", "both", sql.NullInt64{Int64: 12, Valid: true}, sql.NullInt64{Int64: 5, Valid: true}, baseline); err != nil {
		t.Fatal(err)
	}
	// A debounce-only update (empty source) must keep the stored source.
	if err := dbSaveCameraOverride(store, "cam0", "", sql.NullInt64{Int64: 9, Valid: true}, sql.NullInt64{Int64: 4, Valid: true}, baseline); err != nil {
		t.Fatal(err)
	}
	rows, err := dbLoadCameraOverrides(store)
	if err != nil || len(rows) != 1 || rows[0].source != "both" {
		t.Fatalf("debounce-only update changed source: %+v err=%v", rows, err)
	}
	camOverrideMtx.Lock()
	delete(debounceOverride, "cam0")
	delete(holdOverride, "cam0")
	camOverrideMtx.Unlock()
	applyStoredCameraOverrides(app)
	if cfg.Cameras[0].DetectionSource != "both" {
		t.Fatalf("stored source not applied: %q", cfg.Cameras[0].DetectionSource)
	}
	if got := getCamDebounce("cam0", 10); got != 9 {
		t.Fatalf("stored debounce not applied: %d", got)
	}
	if got := getCamHold("cam0", 2); got != 4 {
		t.Fatalf("stored hold not applied: %d", got)
	}
	// config.yaml edited since the override (or cameras reordered): the file
	// wins and the stale override is ignored.
	cfg.Cameras[0].DetectionSource = "rtsp"
	camOverrideMtx.Lock()
	delete(debounceOverride, "cam0")
	delete(holdOverride, "cam0")
	camOverrideMtx.Unlock()
	applyStoredCameraOverrides(app)
	if cfg.Cameras[0].DetectionSource != "rtsp" {
		t.Fatalf("stale override applied over edited YAML: %q", cfg.Cameras[0].DetectionSource)
	}
	if camDebounceOverridden("cam0") {
		t.Fatal("stale debounce override applied over edited YAML")
	}
	// Nor may a debounce-only change bring the stale source back at next boot.
	if err := dbSaveCameraOverride(store, "cam0", "", sql.NullInt64{Int64: 3, Valid: true}, sql.NullInt64{}, camBaselineSig(&cfg, &cfg.Cameras[0])); err != nil {
		t.Fatal(err)
	}
	applyStoredCameraOverrides(app)
	if cfg.Cameras[0].DetectionSource != "rtsp" || getCamDebounce("cam0", 10) != 3 {
		t.Fatalf("after a debounce-only change: source %q, debounce %d", cfg.Cameras[0].DetectionSource, getCamDebounce("cam0", 10))
	}
}

func TestToggleYAMLEditWins(t *testing.T) {
	store, err := openDB(filepath.Join(t.TempDir(), "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	var oldDB = appDB
	appDB = store
	defer func() {
		appDB = oldDB
		setSnapshotsEnabled(true)
	}()
	// Boot with YAML true, then the user turns it off from the UI.
	initToggle("snapshots", true, setSnapshotsEnabled)
	setSnapshotsEnabled(false)
	initToggle("snapshots", true, setSnapshotsEnabled)
	if snapshotsEnabled() {
		t.Fatal("runtime choice lost across restart with unchanged YAML")
	}
	// The user then edits config.yaml to false and back to true: the file wins.
	initToggle("snapshots", false, setSnapshotsEnabled)
	if snapshotsEnabled() {
		t.Fatal("YAML false not applied")
	}
	initToggle("snapshots", true, setSnapshotsEnabled)
	if !snapshotsEnabled() {
		t.Fatal("edited YAML true overridden by stale runtime value")
	}
}

// ---------------- B7: per camera+type Pushover throttle ---------------------

func TestPushThrottleIsPerCameraAndType(t *testing.T) {
	withToggles(t, func() {
		resetPushRearm()
		setPushoverEnabled(true)
		pushRateMtx.Lock()
		pushLastByKey = map[string]int64{}
		pushRateMtx.Unlock()
		defer func() {
			pushRateMtx.Lock()
			pushLastByKey = map[string]int64{}
			pushRateMtx.Unlock()
		}()
		var app = &App{cfg: &Config{}}
		app.cfg.Alerts.Pushover.Enabled = true
		app.cfg.Alerts.Pushover.AppToken = "a"
		app.cfg.Alerts.Pushover.UserKey = "u"
		app.cfg.Alerts.Pushover.MinIntervalS = 3600
		app.cfg.Alerts.Pushover.RearmS = 0
		if tk := pushPrepare(app, "cam1", "motion", "t"); !tk.ok {
			t.Fatal("first alert must pass")
		}
		if tk := pushPrepare(app, "cam1", "motion", "t"); tk.ok {
			t.Fatal("same camera+type must be throttled")
		}
		if tk := pushPrepare(app, "cam1", "person", "t"); !tk.ok {
			t.Fatal("person promotion must not be blocked by a motion alert")
		}
		if tk := pushPrepare(app, "cam2", "motion", "t"); !tk.ok {
			t.Fatal("another camera must not be blocked")
		}
	})
}

// ---------------- B9/A8/A12: startup cleanup and go2rtc config -------------

func TestCleanupManualTemps(t *testing.T) {
	var dataDir = t.TempDir()
	var cfg Config
	configDefaults(&cfg)
	cfg.Server.DataDir = dataDir
	var dir = filepath.Join(dataDir, "manual", "cam0")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	var tmp = filepath.Join(dir, "20260101-000000-x-manual.mp4.ts")
	var final = filepath.Join(dir, "20260101-000000-y-manual.mp4")
	for _, p := range []string{tmp, final} {
		if err := os.WriteFile(p, []byte("data"), 0o640); err != nil {
			t.Fatal(err)
		}
	}
	cleanupManualTemps(&App{cfg: &cfg})
	if _, err := os.Stat(tmp); !os.IsNotExist(err) {
		t.Fatalf("unfinished .mp4.ts not removed (err=%v)", err)
	}
	if _, err := os.Stat(final); err != nil {
		t.Fatal("finished .mp4 must be preserved")
	}
}

func TestGo2rtcWebRTCOptions(t *testing.T) {
	var cfg Config
	configDefaults(&cfg)
	cfg.Server.DataDir = t.TempDir()
	cfg.Stream.WebRTCPort = 9999
	cfg.Stream.WebRTCCandidates = []string{"192.168.1.10:9999"}
	var path, err = writeGo2rtcConfig(&App{cfg: &cfg})
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(path)
	var blob, rerr = os.ReadFile(path)
	if rerr != nil {
		t.Fatal(rerr)
	}
	var text = string(blob)
	for _, want := range []string{"listen: :9999", `- "192.168.1.10:9999"`} {
		if !strings.Contains(text, want) {
			t.Fatalf("generated go2rtc config misses %q:\n%s", want, text)
		}
	}
}

func TestReconcileOrphans(t *testing.T) {
	store, err := openDB(filepath.Join(t.TempDir(), "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	var dataDir = t.TempDir()
	var cfg Config
	configDefaults(&cfg)
	cfg.Server.DataDir = dataDir
	var app = &App{cfg: &cfg, db: store}
	var detDir = filepath.Join(dataDir, "detections", "2026-01-01", "cam0")
	var manDir = filepath.Join(dataDir, "manual", "cam0")
	if err := os.MkdirAll(detDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(manDir, 0o750); err != nil {
		t.Fatal(err)
	}
	var keep = filepath.Join(detDir, "keep.jpg")
	var orphan = filepath.Join(detDir, "orphan.jpg")
	var manual = filepath.Join(manDir, "orphan.mp4")
	for _, p := range []string{keep, orphan, manual} {
		if err := os.WriteFile(p, []byte("data"), 0o640); err != nil {
			t.Fatal(err)
		}
	}
	var old = time.Now().Add(-48 * time.Hour)
	for _, p := range []string{keep, orphan, manual} {
		if err := os.Chtimes(p, old, old); err != nil {
			t.Fatal(err)
		}
	}
	var d = Detection{id: "keep", cameraID: "cam0", camName: "c", detType: "motion", snapshotPath: keep}
	if err := dbInsertDetection(store, &d); err != nil {
		t.Fatal(err)
	}
	reconcileOrphans(app)
	if _, err := os.Stat(keep); err != nil {
		t.Fatal("referenced file was deleted")
	}
	for _, p := range []string{orphan, manual} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatalf("orphan %s was not reclaimed (err=%v)", p, err)
		}
	}
}

// Rows store paths as data_dir was spelled when they were written. A re-spelled
// data_dir (./data -> /app/data, same files) must not turn the whole archive
// into "orphans"; paths that match nothing at all must not purge anything.
func TestReconcileOrphansDataDirRespelled(t *testing.T) {
	store, err := openDB(filepath.Join(t.TempDir(), "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	var dataDir = t.TempDir()
	var cfg Config
	configDefaults(&cfg)
	cfg.Server.DataDir = dataDir
	var app = &App{cfg: &cfg, db: store}
	var detDir = filepath.Join(dataDir, "detections", "2026-01-01", "cam0")
	if err := os.MkdirAll(detDir, 0o750); err != nil {
		t.Fatal(err)
	}
	var a = filepath.Join(detDir, "a.jpg")
	var b = filepath.Join(detDir, "b.jpg")
	var old = time.Now().Add(-48 * time.Hour)
	for _, p := range []string{a, b} {
		if err := os.WriteFile(p, []byte("data"), 0o640); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, old, old); err != nil {
			t.Fatal(err)
		}
	}
	// Same file, data_dir spelled differently when the row was written.
	var d = Detection{id: "a", cameraID: "cam0", camName: "c", detType: "motion", snapshotPath: "./data/detections/2026-01-01/cam0/a.jpg"}
	if err := dbInsertDetection(store, &d); err != nil {
		t.Fatal(err)
	}
	reconcileOrphans(app)
	if _, err := os.Stat(a); err != nil {
		t.Fatal("referenced file deleted after a data_dir re-spelling")
	}
	if _, err := os.Stat(b); !os.IsNotExist(err) {
		t.Fatal("real orphan not reclaimed")
	}
	// Restore b; now the DB only references a path that is not on disk:
	// nothing lines up, so nothing may be deleted.
	if err := os.WriteFile(b, []byte("data"), 0o640); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(b, old, old)
	if _, err := store.db.Exec("UPDATE detections SET snapshot_path='/elsewhere/detections/x/y/z.jpg'"); err != nil {
		t.Fatal(err)
	}
	reconcileOrphans(app)
	for _, p := range []string{a, b} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("%s deleted although no DB path matched the disk", p)
		}
	}
}

// ---------------- A6: raw event retention is independent -------------------

func TestEventsRetentionIndependentOfRecordings(t *testing.T) {
	store, err := openDB(filepath.Join(t.TempDir(), "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	var cfg Config
	configDefaults(&cfg)
	cfg.Server.DataDir = t.TempDir()
	cfg.Server.RetentionDays = 0 // keep recordings forever
	cfg.Server.EventsRetentionDays = 30
	var app = &App{cfg: &cfg, db: store}
	var old = OnvifEvent{id: "old-event", cameraID: "cam0", camName: "c", detType: "motion", createdAt: time.Now().Unix() - 40*24*3600}
	var recent = OnvifEvent{id: "recent-event", cameraID: "cam0", camName: "c", detType: "motion", createdAt: time.Now().Unix() - 2*24*3600}
	for _, e := range []OnvifEvent{old, recent} {
		if err := dbInsertOnvifEvent(store, &e); err != nil {
			t.Fatal(err)
		}
	}
	pruneOnce(app)
	var n = dbCount(store, "SELECT COUNT(*) FROM onvif_events WHERE id='old-event'")
	if n != 0 {
		t.Fatal("old raw event survived events_retention_days while recordings are kept forever")
	}
	if dbCount(store, "SELECT COUNT(*) FROM onvif_events WHERE id='recent-event'") != 1 {
		t.Fatal("recent raw event was pruned")
	}
}
