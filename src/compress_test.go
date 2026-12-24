package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"image"
	"image/color"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// compressFixture returns an app holding one finished detection whose clip is
// padded with 200 kB, and an encoder script that outputs the unpadded clip
// (same footage, much smaller). Every encoder call is appended to calls.log.
func compressFixture(t *testing.T) (app *App, clip string, script func(body string)) {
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
	cfg.Record.Compression.Enabled = true
	cfg.Record.Compression.VaapiDevice = ""
	cfg.Record.Compression.EncoderPath = filepath.Join(dir, "encoder")
	app = &App{cfg: &cfg, db: store}
	compressState.Lock()
	compressState.hwFails, compressState.encoder, compressState.problem = 0, "", ""
	compressState.Unlock()

	small, _ := writeTestClip(t, dir, []uint8{40, 80, 120, 160, 200})
	data, err := os.ReadFile(small)
	if err != nil {
		t.Fatal(err)
	}
	var free = make([]byte, 200_000)
	binary.BigEndian.PutUint32(free, uint32(len(free)))
	copy(free[4:], "free")
	clip = filepath.Join(dir, "detections", "clip.mp4")
	if err := os.MkdirAll(filepath.Dir(clip), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(clip, append(data, free...), 0o640); err != nil {
		t.Fatal(err)
	}
	var end = time.Now().Add(-48 * time.Hour).Unix()
	if err := dbInsertDetection(store, &Detection{id: "d1", cameraID: "cam0", camName: "c", detType: "motion", startedAt: end - 5, endedAt: end, clipPath: clip}); err != nil {
		t.Fatal(err)
	}
	script = func(body string) {
		var src = "#!/bin/sh\necho \"$@\" >> '" + dir + "/calls.log'\nfor out; do :; done\nout=${out#file:}\nsmall='" + small + "'\n" + body + "\n"
		if err := os.WriteFile(cfg.Record.Compression.EncoderPath, []byte(src), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	script(`cp "$small" "$out"`)
	return app, clip, script
}

func mustSize(t *testing.T, p string) int64 {
	t.Helper()
	st, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	return st.Size()
}

func clipComp(t *testing.T, app *App) int {
	t.Helper()
	var v int
	if err := app.db.db.QueryRow("SELECT clip_comp FROM detections WHERE id='d1'").Scan(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

func assertNoTemp(t *testing.T, clip string) {
	t.Helper()
	if _, err := os.Stat(clip + compressTmpSuffix); err == nil {
		t.Fatal("work file left behind")
	}
}

func encoderCalls(app *App) []string {
	b, _ := os.ReadFile(filepath.Join(app.cfg.Server.DataDir, "calls.log"))
	return strings.FieldsFunc(string(b), func(r rune) bool { return r == '\n' })
}

func TestCompressReplacesClipOnce(t *testing.T) {
	app, clip, _ := compressFixture(t)
	var before = mustSize(t, clip)
	compressPass(context.Background(), app)
	var after = mustSize(t, clip)
	if after >= before || clipComp(t, app) != compDone {
		t.Fatalf("not compressed: %d -> %d, state %d", before, after, clipComp(t, app))
	}
	assertNoTemp(t, clip)
	d, _ := getDetection(app.db, "d1")
	if d.sizeBytes != after {
		t.Fatalf("size_bytes = %d, want %d", d.sizeBytes, after)
	}
	if st, _ := os.Stat(clip); st.Mode().Perm() != 0o640 {
		t.Fatalf("permissions changed to %v", st.Mode().Perm())
	}
	if js := compressionJSON(app); !strings.Contains(js, `"done":1`) || !strings.Contains(js, `"saved_bytes":`+strconv.FormatInt(before-after, 10)) || !strings.Contains(js, `"encoder":"cpu"`) {
		t.Fatalf("status: %s", js)
	}
	compressPass(context.Background(), app)
	if n := len(encoderCalls(app)); n != 1 {
		t.Fatalf("encoder ran %d times, want 1", n)
	}
}

func TestCompressKeepsOriginal(t *testing.T) {
	for name, tc := range map[string]struct {
		script string
		state  int
	}{
		"encoder error":   {`echo boom >&2; exit 1`, -1},
		"truncated file":  {`head -c 300 "$small" > "$out"`, -1},
		"empty file":      {`: > "$out"`, -1},
		"no output":       {`true`, -1},
		"not smaller":     {`cp "${out%.compress.tmp}" "$out"`, compSkipped},
		"other footage":   {`cp "$small.other" "$out"`, -1},
		"fewer frames":    {`cp "$small.short" "$out"`, -1},
		"locked meantime": {`cp "$small" "$out"; touch "$small.lock"; while [ -e "$small.lock" ]; do sleep 0.02; done`, 0},
	} {
		t.Run(name, func(t *testing.T) {
			app, clip, script := compressFixture(t)
			var small = filepath.Join(app.cfg.Server.DataDir, "clip.mp4")
			other, _ := writeTestClip(t, t.TempDir(), []uint8{200, 80, 120, 160, 200})
			short, _ := writeTestClip(t, t.TempDir(), []uint8{40, 80})
			for from, to := range map[string]string{other: small + ".other", short: small + ".short"} {
				if err := os.Rename(from, to); err != nil {
					t.Fatal(err)
				}
			}
			script(tc.script)
			want, _ := os.ReadFile(clip)
			if strings.Contains(tc.script, ".lock") {
				go func() {
					for {
						if _, err := os.Stat(small + ".lock"); err == nil {
							_ = dbSetLocked(app.db, "d1", true)
							_ = os.Remove(small + ".lock")
							return
						}
						time.Sleep(10 * time.Millisecond)
					}
				}()
			}
			compressPass(context.Background(), app)
			got, _ := os.ReadFile(clip)
			if !bytes.Equal(got, want) {
				t.Fatal("the original was modified")
			}
			if s := clipComp(t, app); s != tc.state {
				t.Fatalf("state = %d, want %d", s, tc.state)
			}
			assertNoTemp(t, clip)
		})
	}
}

func TestCompressGivesUpAfterMaxAttempts(t *testing.T) {
	app, _, script := compressFixture(t)
	script("exit 1")
	for range compressMaxAttempts + 2 {
		compressPass(context.Background(), app)
	}
	if n := len(encoderCalls(app)); n != compressMaxAttempts {
		t.Fatalf("encoder ran %d times, want %d", n, compressMaxAttempts)
	}
	if js := compressionJSON(app); !strings.Contains(js, `"failed":1`) {
		t.Fatalf("status: %s", js)
	}
}

// A full disk or a broken encoder says nothing about the clip: once fixed, the
// clip must still be compressed, however long the problem lasted.
func TestCompressSurvivesTemporaryProblems(t *testing.T) {
	app, clip, script := compressFixture(t)
	var before = mustSize(t, clip)
	app.cfg.Record.Compression.VaapiDevice = clip // any existing file
	script(`echo "av_interleaved_write_frame(): No space left on device" >&2; exit 1`)
	for range compressMaxAttempts + 2 {
		compressPass(context.Background(), app)
	}
	if s := clipComp(t, app); s != 0 {
		t.Fatalf("full disk counted against the clip (state %d)", s)
	}
	if compressState.hwFails != 0 {
		t.Fatal("full disk counted against the GPU")
	}

	// Given up on for good by an earlier run: one more try after a restart.
	if _, err := app.db.db.Exec("UPDATE detections SET clip_comp=?", -compressMaxAttempts); err != nil {
		t.Fatal(err)
	}
	startCompression(app)()
	script(`cp "$small" "$out"`)
	compressPass(context.Background(), app)
	if mustSize(t, clip) >= before || clipComp(t, app) != compDone {
		t.Fatalf("clip not compressed once the problem is fixed (state %d)", clipComp(t, app))
	}
}

func TestCheckEncoder(t *testing.T) {
	app, _, _ := compressFixture(t)
	var enc = app.cfg.Record.Compression.EncoderPath
	for name, tc := range map[string]struct {
		script string
		mode   os.FileMode
		ok     bool
	}{
		"works":           {"#!/bin/sh\necho version 1", 0o755, true},
		"missing library": {"#!/bin/sh\necho 'libx264.so: not found' >&2; exit 127", 0o755, false},
		"not executable":  {"#!/bin/sh\n", 0o644, false},
		"other CPU":       {"\x7fELF garbage", 0o755, false},
		"missing":         {"", 0, false},
	} {
		t.Run(name, func(t *testing.T) {
			_ = os.Remove(enc)
			if tc.mode != 0 {
				if err := os.WriteFile(enc, []byte(tc.script), tc.mode); err != nil {
					t.Fatal(err)
				}
			}
			var err = checkEncoder(context.Background(), enc)
			if (err == nil) != tc.ok {
				t.Fatalf("err = %v", err)
			}
			var js = compressionJSON(app)
			if !strings.Contains(js, `"available":`+boolJSON(tc.ok)) || tc.ok != strings.Contains(js, `"problem":""`) {
				t.Fatalf("status: %s", js)
			}
			if name == "missing library" && !strings.Contains(js, "libx264.so") {
				t.Fatalf("cause not reported: %s", js)
			}
		})
	}
}

func TestCompressCandidates(t *testing.T) {
	withToggles(t, func() {
		app, _, _ := compressFixture(t)
		var count = func() int {
			t.Helper()
			c, err := listCompressCandidates(app, time.Now(), 10)
			if err != nil {
				t.Fatal(err)
			}
			return len(c)
		}
		var set = func(q string) {
			t.Helper()
			if _, err := app.db.db.Exec("UPDATE detections SET " + q); err != nil {
				t.Fatal(err)
			}
		}
		setS3UploadEnabled(false)
		if count() != 1 {
			t.Fatal("finished clip not selected")
		}
		app.cfg.Record.Compression.AfterHours = 72
		if count() != 0 {
			t.Fatal("clip selected before after_hours")
		}
		app.cfg.Record.Compression.AfterHours = 24
		set("locked=1")
		if count() != 0 {
			t.Fatal("locked clip selected")
		}
		set("locked=0, s3_expected=1, uploaded=0")
		if count() != 1 {
			t.Fatal("S3 off must not hold clips back")
		}
		setS3UploadEnabled(true)
		if count() != 0 {
			t.Fatal("clip selected before its S3 upload")
		}
		set("uploaded=1")
		if count() != 1 {
			t.Fatal("uploaded clip not selected")
		}
		set("clip_path='x.ts'")
		if count() != 0 {
			t.Fatal(".ts clip selected")
		}
	})
}

func TestCompressGPUFallsBackToCPU(t *testing.T) {
	app, clip, script := compressFixture(t)
	app.cfg.Record.Compression.VaapiDevice = filepath.Join(t.TempDir(), "renderD128")
	var before = mustSize(t, clip)
	// Device absent: CPU only, not counted as a failure.
	script(`case "$*" in *init_hw_device*) exit 1;; esac; exit 1`)
	compressPass(context.Background(), app)
	if calls := encoderCalls(app); len(calls) != 1 || strings.Contains(calls[0], "vaapi") {
		t.Fatalf("calls without a device: %q", calls)
	}
	// Device present but the GPU encoder fails: the CPU does the job.
	if err := os.WriteFile(app.cfg.Record.Compression.VaapiDevice, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	script(`case "$*" in *init_hw_device*) echo nope >&2; exit 1;; esac; cp "$small" "$out"`)
	compressPass(context.Background(), app)
	if mustSize(t, clip) >= before || clipComp(t, app) != compDone {
		t.Fatal("no CPU fallback")
	}
	if !strings.Contains(compressionJSON(app), `"encoder":"cpu"`) {
		t.Fatal("encoder not reported as cpu")
	}
}

func TestCompressGPUStopsAfterRepeatedFailures(t *testing.T) {
	app, clip, script := compressFixture(t)
	app.cfg.Record.Compression.VaapiDevice = clip // any existing file
	script(`case "$*" in *init_hw_device*) echo gpu >> "$small.gpu"; exit 1;; esac; cp "$small" "$out"`)
	for range compressMaxHWFails + 2 {
		if err := encodeClip(context.Background(), app.cfg.Record.Compression, clip, clip+compressTmpSuffix); err != nil {
			t.Fatal(err)
		}
	}
	b, _ := os.ReadFile(filepath.Join(app.cfg.Server.DataDir, "clip.mp4.gpu"))
	if n := strings.Count(string(b), "gpu"); n != compressMaxHWFails {
		t.Fatalf("GPU tried %d times, want %d", n, compressMaxHWFails)
	}
}

func TestCompressStopKillsEncoder(t *testing.T) {
	app, clip, script := compressFixture(t)
	script(`echo partial > "$out"; exec sleep 60`)
	ctx, cancel := context.WithCancel(context.Background())
	var done = make(chan struct{})
	go func() { compressPass(ctx, app); close(done) }()
	for range 500 {
		if _, err := os.Stat(clip + compressTmpSuffix); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("encoder not killed")
	}
	assertNoTemp(t, clip)
	if s := clipComp(t, app); s != 0 {
		t.Fatalf("shutdown counted as a failure (state %d)", s)
	}
}

func TestCleanupCompressTemps(t *testing.T) {
	app, clip, _ := compressFixture(t)
	if err := os.WriteFile(clip+compressTmpSuffix, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	cleanupCompressTemps(app)
	assertNoTemp(t, clip)
	if mustSize(t, clip) == 0 {
		t.Fatal("clip touched")
	}
}

func TestSamePicture(t *testing.T) {
	var draw = func(w, h int, f func(x, y float64) uint8) image.Image {
		var m = image.NewGray(image.Rect(0, 0, w, h))
		for y := range h {
			for x := range w {
				m.SetGray(x, y, color.Gray{Y: f(float64(x)/float64(w), float64(y)/float64(h))})
			}
		}
		return m
	}
	var scene = func(x, y float64) uint8 {
		if x > 0.3 && x < 0.6 && y > 0.4 {
			return 200
		}
		return uint8(40 + 60*y)
	}
	var ref = draw(640, 360, scene)
	var limited = func(x, y float64) uint8 { return uint8(16 + float64(scene(x, y))*219/255) }
	if !samePicture(ref, draw(320, 180, limited)) {
		t.Fatal("scaled picture in another color range rejected")
	}
	if samePicture(ref, draw(320, 180, func(x, y float64) uint8 { return 0 })) {
		t.Fatal("blank picture accepted")
	}
	if samePicture(ref, draw(320, 180, func(x, y float64) uint8 { return scene(y, x) })) {
		t.Fatal("scrambled picture accepted")
	}
	var dark = draw(640, 360, func(x, y float64) uint8 { return 18 })
	if !samePicture(dark, draw(320, 180, func(x, y float64) uint8 { return 16 })) {
		t.Fatal("black night rejected")
	}
	if samePicture(dark, ref) {
		t.Fatal("different picture accepted for a uniform original")
	}
}

func TestEncoderArgs(t *testing.T) {
	var cfg Config
	configDefaults(&cfg)
	var c = cfg.Record.Compression
	var cpu = encoderArgs(c, false, "in.mp4", "out.mp4")
	for _, want := range []string{"libx264", "file:in.mp4", `scale=w=-2:h=trunc(min(1080\,ih)/2)*2`, "yuv420p"} {
		if !slices.Contains(cpu, want) {
			t.Fatalf("missing %q in %q", want, cpu)
		}
	}
	var gpu = encoderArgs(c, true, "in.mp4", "out.mp4")
	for _, want := range []string{"h264_vaapi", "vaapi=gpu:/dev/dri/renderD128", `scale_vaapi=format=nv12:w=-2:h=trunc(min(1080\,ih)/2)*2`} {
		if !slices.Contains(gpu, want) {
			t.Fatalf("missing %q in %q", want, gpu)
		}
	}
	c.MaxHeight = 0
	if slices.Contains(encoderArgs(c, false, "a", "b"), "-vf") || !slices.Contains(encoderArgs(c, true, "a", "b"), "scale_vaapi=format=nv12") {
		t.Fatal("max_height 0 must not scale")
	}
}

func TestCompressionConfig(t *testing.T) {
	var load = func(block string) (*Config, error) {
		var p = filepath.Join(t.TempDir(), "c.yaml")
		if err := os.WriteFile(p, []byte("server:\n  auth: {username: a, password: b}\nrecord:\n  compression:\n"+block), 0o600); err != nil {
			t.Fatal(err)
		}
		return loadConfig(p)
	}
	cfg, err := load("    enabled: true\n    max_height: 720\n")
	if err != nil {
		t.Fatal(err)
	}
	var want = CompressionCfg{Enabled: true, AfterHours: 24, MaxHeight: 720, CRF: 32, Preset: "veryfast", Threads: 2, VaapiDevice: "/dev/dri/renderD128", EncoderPath: defaultEncoderPath}
	if cfg.Record.Compression != want {
		t.Fatalf("got %+v", cfg.Record.Compression)
	}
	cfg, err = load("    crf: 99\n    threads: 0\n    preset: placebo\n    max_height: 0\n    after_hours: 0\n    vaapi_device: \"\"\n")
	if err != nil {
		t.Fatal(err)
	}
	want = CompressionCfg{CRF: 32, Preset: "veryfast", Threads: 2, EncoderPath: defaultEncoderPath}
	if cfg.Record.Compression != want {
		t.Fatalf("got %+v", cfg.Record.Compression)
	}
	if _, err = load("    quality: 3\n"); err == nil || !strings.Contains(err.Error(), "record.compression") {
		t.Fatalf("unknown key accepted: %v", err)
	}
}

// TestCompressRealEncoder runs the shipped encoder, on a real clip if one is
// given (CI runs it on the synthetic one, in the gpu image):
// TAPONVR_TEST_ENCODER=<ffmpeg> [TAPONVR_TEST_CLIP=<mp4>] go test -run RealEncoder ./src
func TestCompressRealEncoder(t *testing.T) {
	var enc = os.Getenv("TAPONVR_TEST_ENCODER")
	if enc == "" {
		t.Skip("TAPONVR_TEST_ENCODER not set")
	}
	app, clip, _ := compressFixture(t)
	var src = clip
	if p := os.Getenv("TAPONVR_TEST_CLIP"); p != "" {
		src = p
	}
	data, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(clip, data, 0o640); err != nil {
		t.Fatal(err)
	}
	app.cfg.Record.Compression.EncoderPath = enc
	compressPass(context.Background(), app)
	if s := clipComp(t, app); s != compDone {
		t.Fatalf("state = %d", s)
	}
	if _, ok := firstPicture(clip); !ok {
		t.Fatal("first picture not decodable: the picture check never runs")
	}
	t.Logf("%d -> %d bytes", len(data), mustSize(t, clip))
}
