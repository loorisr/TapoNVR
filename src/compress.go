package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/color"
	"io/fs"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	mp4codecs "github.com/bluenviron/mediacommon/v2/pkg/formats/mp4/codecs"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/pmp4"
)

// ---------------- clip compression (record.compression) -----------------
// Clips are stored exactly as the camera encoded them. When enabled, clips
// older than after_hours are re-encoded one at a time, at low priority, by an
// external H.264 encoder (the minimal ffmpeg shipped in the Docker image, see
// scripts/build-encoder.sh), on the Intel GPU when there is one and on the CPU
// otherwise. The original is replaced only once the new file
// was read back and matches it; locked recordings are never touched.

// Values of detections.clip_comp. Negative values count failed attempts.
const (
	compDone    = 1 // the clip was replaced by its compressed version
	compSkipped = 2 // re-encoding would not save enough: original kept
)

const (
	compressMaxAttempts = 3
	compressEvery       = 5 * time.Minute
	compressTimeout     = 2 * time.Hour
	// A GPU encodes far faster than real time: give up early if it hangs.
	compressTimeoutHW = 20 * time.Minute
	// After this many GPU failures in a row, only the CPU is used until restart.
	compressMaxHWFails = 3
	// compressMinGain is the minimum saving that justifies a second lossy pass.
	compressMinGain = 0.10
	// compressTmpSuffix marks work files: cleanupCompressTemps removes them.
	compressTmpSuffix = ".compress.tmp"
)

var errNoGain = errors.New("no worthwhile gain")

// Not the clip's fault, so not counted as failed attempts: the clip is simply
// tried again on a later pass.
var (
	errDiskSpace   = errors.New("not enough free disk space")
	errClipChanged = errors.New("recording locked, deleted or changed meanwhile")
)

// compressState is what the status API reports.
var compressState struct {
	sync.Mutex
	problem string // why the encoder cannot run ("" = it can)
	running string // detection being compressed
	encoder string // "vaapi" or "cpu": what produced the last clip
	hwFails int    // consecutive GPU failures
}

// startCompression runs the background worker and returns a function that
// stops it, waiting (briefly) for the encoder to be killed and its work file
// removed. It is a no-op when compression is off.
func startCompression(app *App) (stop func()) {
	if !app.cfg.Record.Compression.Enabled {
		return func() {}
	}
	cleanupCompressTemps(app)
	// Clips given up on get one more chance per start: what made them fail may
	// have been fixed since (disk, encoder, GPU, new version).
	_, _ = app.db.db.Exec("UPDATE detections SET clip_comp=? WHERE clip_comp<=?", 1-compressMaxAttempts, -compressMaxAttempts)
	ctx, cancel := context.WithCancel(context.Background())
	var done = make(chan struct{})
	go func() {
		defer close(done)
		var warned bool
		// Check the encoder now (the Status tab shows the result), but leave
		// the boot sequence (streams, prune) alone for a minute.
		for first := true; ; first = false {
			var err = checkEncoder(ctx, app.cfg.Record.Compression.EncoderPath)
			if err != nil && !warned && ctx.Err() == nil {
				logIt(LWARN, "clip compression is enabled but the encoder is not usable; clips are kept as they are", map[string]string{"encoder": app.cfg.Record.Compression.EncoderPath, "error": err.Error(), "hint": "use the -gpu Docker image, or set record.compression.encoder_path"})
			}
			warned = err != nil
			var wait = compressEvery
			if first {
				wait = time.Minute
			} else if err == nil {
				compressPass(ctx, app)
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(wait):
			}
		}
	}()
	return func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			logIt(LWARN, "clip compression did not stop in time", nil)
		}
	}
}

// checkEncoder verifies that the encoder starts: it can be missing (standard
// image), built for another CPU or lack a library. Without this check, every
// clip would be counted as failed.
func checkEncoder(ctx context.Context, path string) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var cmd = exec.CommandContext(ctx, path, "-version")
	cmd.Env = encoderEnv()
	cmd.WaitDelay = 5 * time.Second
	out, err := cmd.CombinedOutput()
	var problem string
	if err != nil {
		problem = strings.TrimSpace(err.Error() + " " + truncateForLog(string(out), 300))
		err = errors.New(problem)
	}
	compressState.Lock()
	compressState.problem = problem
	compressState.Unlock()
	return err
}

// encoderEnv passes only the libva settings (driver name/path overrides) on.
func encoderEnv() []string {
	var env = []string{}
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "LIBVA_") {
			env = append(env, kv)
		}
	}
	return env
}

// compressPass compresses every eligible clip, newest first (the newest ones
// stay on disk the longest). A clip that fails is retried on a later pass.
func compressPass(ctx context.Context, app *App) {
	var tried = map[string]bool{}
	var noSpace int
	defer func() {
		if noSpace > 0 {
			logIt(LWARN, "clip compression postponed: not enough free disk space", map[string]string{"clips": strconv.Itoa(noSpace), "data_dir": app.cfg.Server.DataDir})
		}
	}()
	for ctx.Err() == nil {
		cands, err := listCompressCandidates(app, time.Now(), 50)
		if err != nil {
			logIt(LWARN, "clip compression query failed", map[string]string{"error": err.Error()})
			return
		}
		var progress bool
		for _, c := range cands {
			if ctx.Err() != nil {
				return
			}
			if tried[c.id] || isClipPending(c.id) {
				continue
			}
			tried[c.id] = true
			progress = true
			compressState.Lock()
			compressState.running = c.id
			compressState.Unlock()
			if err := compressDetection(ctx, app, c.id, c.clip); errors.Is(err, errDiskSpace) {
				noSpace++ // keep going: a smaller clip may fit, and frees space
			}
			compressState.Lock()
			compressState.running = ""
			compressState.Unlock()
		}
		if !progress {
			return
		}
	}
}

type compressCandidate struct{ id, clip string }

// listCompressCandidates returns unlocked MP4 clips that ended more than
// after_hours ago and were not handled yet. While S3 upload is on, a clip still
// waiting for its upload is left alone so the bucket receives the original.
func listCompressCandidates(app *App, now time.Time, limit int) ([]compressCandidate, error) {
	var cutoff = now.Add(-time.Duration(app.cfg.Record.Compression.AfterHours) * time.Hour).Unix()
	var q = "SELECT id, clip_path FROM detections WHERE COALESCE(clip_comp,0) <= 0 AND COALESCE(clip_comp,0) > ? AND COALESCE(locked,0)=0 AND ended_at <= ? AND LOWER(COALESCE(clip_path,'')) LIKE '%.mp4'"
	if s3UploadEnabled() {
		q += " AND (COALESCE(s3_expected,0)=0 OR COALESCE(uploaded,0)=1)"
	}
	rows, err := app.db.db.Query(q+" ORDER BY ended_at DESC LIMIT ?", -compressMaxAttempts, cutoff, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []compressCandidate
	for rows.Next() {
		var c compressCandidate
		if err := rows.Scan(&c.id, &c.clip); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// compressDetection compresses one clip and records the outcome.
func compressDetection(ctx context.Context, app *App, id string, clip string) error {
	var fields = map[string]string{"id": id, "path": clip}
	var t0 = time.Now()
	before, after, err := compressClip(ctx, app, id, clip)
	switch {
	case err == nil:
		fields["before_mb"] = fmt.Sprintf("%.1f", float64(before)/1e6)
		fields["after_mb"] = fmt.Sprintf("%.1f", float64(after)/1e6)
		fields["took_s"] = strconv.Itoa(int(time.Since(t0).Seconds()))
		logIt(LINFO, "clip compressed", fields)
	case ctx.Err() != nil:
		// Shutting down: not a failure, the clip is retried after the restart.
	case errors.Is(err, errDiskSpace):
		// Reported once per pass by compressPass.
	case errors.Is(err, errClipChanged):
		logIt(LINFO, "clip compression dropped: "+err.Error(), fields)
	case errors.Is(err, errNoGain):
		_, _ = app.db.db.Exec("UPDATE detections SET clip_comp=? WHERE id=?", compSkipped, id)
		logIt(LDEBUG, "clip compression skipped (no worthwhile gain)", fields)
	default:
		_, _ = app.db.db.Exec("UPDATE detections SET clip_comp=COALESCE(clip_comp,0)-1 WHERE id=?", id)
		fields["error"] = err.Error()
		logIt(LWARN, "clip compression failed, original kept", fields)
	}
	return err
}

// compressClip re-encodes clip next to itself, checks the result and swaps it
// in. The original is left untouched on any error.
func compressClip(ctx context.Context, app *App, id string, clip string) (before int64, after int64, err error) {
	if !pathInsideDir(app.cfg.Server.DataDir, clip) {
		return 0, 0, fmt.Errorf("clip outside data_dir")
	}
	st, err := os.Stat(clip)
	if err != nil {
		return 0, 0, err
	}
	before = st.Size()
	if free, total := fsFreeTotal(filepath.Dir(clip)); total > 0 && free < before {
		return before, 0, errDiskSpace
	}
	// Unreadable original: fail before spending minutes on encoding it.
	if _, _, err := mp4VideoInfo(clip); err != nil {
		return before, 0, fmt.Errorf("read original: %w", err)
	}
	var tmp = clip + compressTmpSuffix
	defer os.Remove(tmp)
	if err := encodeClip(ctx, app.cfg.Record.Compression, clip, tmp); err != nil {
		return before, 0, err
	}
	nst, err := os.Stat(tmp)
	if err != nil {
		return before, 0, err
	}
	after = nst.Size()
	if float64(after) > float64(before)*(1-compressMinGain) {
		return before, after, errNoGain
	}
	if err := os.Chmod(tmp, st.Mode().Perm()); err != nil {
		return before, after, err
	}
	// On disk before it replaces the original: a power cut must leave one of
	// the two intact.
	if err := syncFile(tmp); err != nil {
		return before, after, err
	}
	// Claim the row first: it fails when the recording was locked, deleted or
	// given another clip while the encoder was running. A crash right after
	// this only leaves an uncompressed clip marked as done, whereas swapping
	// first could re-encode an already compressed clip.
	res, err := app.db.db.Exec("UPDATE detections SET clip_comp=?, clip_saved=? WHERE id=? AND clip_path=? AND COALESCE(locked,0)=0", compDone, before-after, id, clip)
	if err != nil {
		return before, after, err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return before, after, errClipChanged
	}
	if err := os.Rename(tmp, clip); err != nil {
		_, _ = app.db.db.Exec("UPDATE detections SET clip_comp=0, clip_saved=0 WHERE id=?", id)
		return before, after, err
	}
	det, derr := getDetection(app.db, id)
	if derr == nil && det == nil {
		// Deleted between the claim and the rename: do not leave an orphan.
		_ = os.Remove(clip)
	} else if det != nil {
		_ = dbSetSize(app.db, id, detectionSize(det))
	}
	return before, after, nil
}

// syncFile forces a file written by another process to disk.
func syncFile(path string) error {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

// encodeClip encodes and verifies in -> out, on the GPU when it is available
// and on the CPU otherwise or when the GPU result is not good.
func encodeClip(ctx context.Context, c CompressionCfg, in, out string) error {
	compressState.Lock()
	var hw = c.VaapiDevice != "" && compressState.hwFails < compressMaxHWFails
	compressState.Unlock()
	if hw {
		if _, err := os.Stat(c.VaapiDevice); err != nil {
			hw = false
		}
	}
	if hw {
		var err = runEncoder(ctx, c, true, in, out)
		if err == nil {
			err = verifyCompressed(in, out, true)
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(err, errDiskSpace) {
			return err // the GPU is not to blame and the CPU would do no better
		}
		compressState.Lock()
		if err == nil {
			compressState.hwFails = 0
			compressState.encoder = "vaapi"
			compressState.Unlock()
			return nil
		}
		compressState.hwFails++
		var fails = compressState.hwFails
		compressState.Unlock()
		logIt(LWARN, "GPU clip compression failed, using the CPU", map[string]string{"device": c.VaapiDevice, "error": err.Error(), "failures": strconv.Itoa(fails), "hint": "the container needs the device and its group (see record.compression in the README)"})
	}
	if err := runEncoder(ctx, c, false, in, out); err != nil {
		return err
	}
	if err := verifyCompressed(in, out, false); err != nil {
		return err
	}
	compressState.Lock()
	compressState.encoder = "cpu"
	compressState.Unlock()
	return nil
}

// encoderArgs builds the encoder command line.
func encoderArgs(c CompressionCfg, hw bool, in, out string) []string {
	var threads = strconv.Itoa(c.Threads)
	var quality = strconv.Itoa(c.CRF)
	var args = []string{"-nostdin", "-hide_banner", "-v", "error", "-y"}
	if hw {
		// Decoding, scaling and encoding all stay on the GPU.
		args = append(args, "-init_hw_device", "vaapi=gpu:"+c.VaapiDevice, "-filter_hw_device", "gpu",
			"-hwaccel", "vaapi", "-hwaccel_device", "gpu", "-hwaccel_output_format", "vaapi")
	} else {
		args = append(args, "-threads", threads)
	}
	args = append(args, "-i", "file:"+in, "-map", "0:v:0", "-an", "-map_metadata", "-1")
	// Never enlarges; -2 keeps the ratio with an even width.
	var size string
	if c.MaxHeight > 0 {
		size = fmt.Sprintf("w=-2:h=trunc(min(%d\\,ih)/2)*2", c.MaxHeight)
	}
	if hw {
		// low_power selects the fixed-function encoder, the only one recent
		// Intel chips (N100...) have. QP and CRF use the same scale.
		args = append(args, "-vf", strings.Join(slices.DeleteFunc([]string{"scale_vaapi=format=nv12", size}, func(s string) bool { return s == "" }), ":"),
			"-c:v", "h264_vaapi", "-low_power", "1", "-rc_mode", "CQP", "-qp", quality, "-bf", "0")
	} else {
		if size != "" {
			args = append(args, "-vf", "scale="+size)
		}
		args = append(args, "-c:v", "libx264", "-preset", c.Preset, "-crf", quality, "-pix_fmt", "yuv420p", "-threads", threads)
	}
	return append(args,
		// A keyframe every 60 frames keeps seeking (and LLM keyframes) usable.
		"-g", "60",
		// Keep the camera's own timestamps: no frame duplicated or dropped.
		"-fps_mode", "passthrough", "-video_track_timescale", "90000",
		"-movflags", "+faststart", "-f", "mp4", "file:"+out)
}

// runEncoder runs the encoder at the lowest CPU priority.
func runEncoder(ctx context.Context, c CompressionCfg, hw bool, in, out string) error {
	var timeout = compressTimeout
	if hw {
		timeout = compressTimeoutHW
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var cmd = exec.CommandContext(ctx, c.EncoderPath, encoderArgs(c, hw, in, out)...)
	cmd.Env = encoderEnv()
	var stderr bytes.Buffer
	cmd.Stderr = &limitedWriter{buf: &stderr, max: 4096}
	cmd.WaitDelay = 5 * time.Second
	if err := cmd.Start(); err != nil {
		return err
	}
	// Recording and live view always come first.
	_ = syscall.Setpriority(syscall.PRIO_PROCESS, cmd.Process.Pid, 19)
	if err := cmd.Wait(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if msg := strings.ToLower(stderr.String()); strings.Contains(msg, "no space left") || strings.Contains(msg, "quota exceeded") {
			return errDiskSpace
		}
		return fmt.Errorf("encoder: %w: %s", err, truncateForLog(strings.TrimSpace(stderr.String()), 300))
	}
	return nil
}

// limitedWriter keeps the first max bytes and discards the rest.
type limitedWriter struct {
	buf *bytes.Buffer
	max int
}

func (l *limitedWriter) Write(p []byte) (int, error) {
	if room := l.max - l.buf.Len(); room > 0 {
		l.buf.Write(p[:min(room, len(p))])
	}
	return len(p), nil
}

// verifyCompressed reads both files back: the new one must be a playable H.264
// MP4 holding the same footage, or the original must not be replaced. The first
// pictures are compared too; needPicture makes that check mandatory (a GPU
// driver can produce a valid file full of garbage).
func verifyCompressed(orig, compressed string, needPicture bool) error {
	of, od, err := mp4VideoInfo(orig)
	if err != nil {
		return fmt.Errorf("read original: %w", err)
	}
	nf, nd, err := mp4VideoInfo(compressed)
	if err != nil {
		return fmt.Errorf("read compressed: %w", err)
	}
	// A frame damaged by packet loss may not decode: tolerate 2 % (+2 frames).
	if nf < of-of/50-2 || nf > of+2 {
		return fmt.Errorf("frame count mismatch: %d in the original, %d compressed", of, nf)
	}
	if diff := (od - nd).Abs(); diff > time.Second+od/50 {
		return fmt.Errorf("duration mismatch: %s in the original, %s compressed", od, nd)
	}
	a, okA := firstPicture(orig)
	b, okB := firstPicture(compressed)
	if !okA || !okB {
		if needPicture {
			return fmt.Errorf("could not decode the first picture to compare it")
		}
		return nil
	}
	if !samePicture(a, b) {
		return fmt.Errorf("the compressed picture does not match the original")
	}
	return nil
}

// firstPicture decodes the first keyframe of an MP4 clip.
func firstPicture(path string) (image.Image, bool) {
	kfs, err := mp4Keyframes(path, 2) // first and last
	if err != nil || len(kfs) == 0 {
		return nil, false
	}
	return decodeH264AUToImage(kfs[0].au, "clip")
}

// samePicture tells whether two pictures of any size show the same thing. It
// correlates coarse brightness grids: insensitive to compression, scaling and
// color range, but not to a blank or scrambled picture.
func samePicture(a, b image.Image) bool {
	var ga, gb = lumaGrid(a), lumaGrid(b)
	var ma, mb float64
	for i := range ga {
		ma += ga[i] / float64(len(ga))
		mb += gb[i] / float64(len(gb))
	}
	var cov, va, vb float64
	for i := range ga {
		cov += (ga[i] - ma) * (gb[i] - mb)
		va += (ga[i] - ma) * (ga[i] - ma)
		vb += (gb[i] - mb) * (gb[i] - mb)
	}
	// Uniform original (lens covered, black night): nothing to correlate.
	if sd := math.Sqrt(va / float64(len(ga))); sd < 2 {
		return math.Abs(ma-mb) < 25 && math.Sqrt(vb/float64(len(gb))) < 10
	}
	return vb > 0 && cov/math.Sqrt(va*vb) > 0.8
}

// lumaGrid averages the brightness (0..255) of a picture over a 32x18 grid.
func lumaGrid(img image.Image) []float64 {
	const gw, gh, sub = 32, 18, 6
	var r = img.Bounds()
	var out = make([]float64, gw*gh)
	for y := range gh * sub {
		for x := range gw * sub {
			var c = img.At(r.Min.X+(2*x+1)*r.Dx()/(2*gw*sub), r.Min.Y+(2*y+1)*r.Dy()/(2*gh*sub))
			out[y/sub*gw+x/sub] += float64(color.GrayModel.Convert(c).(color.Gray).Y) / (sub * sub)
		}
	}
	return out
}

// mp4VideoInfo returns the number of frames and the duration of the H.264 track.
func mp4VideoInfo(path string) (int, time.Duration, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, 0, err
	}
	defer f.Close()
	var pres pmp4.Presentation
	if err := pres.Unmarshal(f); err != nil {
		return 0, 0, err
	}
	for _, t := range pres.Tracks {
		if c, ok := t.Codec.(*mp4codecs.H264); !ok || len(c.SPS) == 0 || len(c.PPS) == 0 || len(t.Samples) == 0 || t.TimeScale == 0 {
			continue
		}
		if t.Samples[0].IsNonSyncSample {
			return 0, 0, fmt.Errorf("does not start with a keyframe")
		}
		var total uint64
		for _, s := range t.Samples {
			total += uint64(s.Duration)
		}
		return len(t.Samples), time.Duration(float64(total) / float64(t.TimeScale) * float64(time.Second)), nil
	}
	return 0, 0, fmt.Errorf("no H264 track")
}

// cleanupCompressTemps removes work files left by a crash or SIGKILL.
func cleanupCompressTemps(app *App) {
	for _, root := range []string{"/detections", "/manual"} {
		_ = filepath.WalkDir(app.cfg.Server.DataDir+root, func(p string, de fs.DirEntry, err error) error {
			if err == nil && !de.IsDir() && strings.HasSuffix(de.Name(), compressTmpSuffix) {
				_ = os.Remove(p)
			}
			return nil
		})
	}
}

// compressionJSON reports the feature to GET /api/system/status.
func compressionJSON(app *App) string {
	var c = app.cfg.Record.Compression
	var done, saved, skipped, failed int64
	_ = app.db.db.QueryRow("SELECT COALESCE(SUM(clip_comp=1),0), COALESCE(SUM(clip_saved),0), COALESCE(SUM(clip_comp=2),0), COALESCE(SUM(clip_comp<=?),0) FROM detections", -compressMaxAttempts).Scan(&done, &saved, &skipped, &failed)
	compressState.Lock()
	defer compressState.Unlock()
	return `"compression":{` + kvRaw("enabled", boolJSON(c.Enabled)) +
		"," + kvRaw("available", boolJSON(c.Enabled && compressState.problem == "")) +
		"," + kv("problem", compressState.problem) +
		"," + kv("encoder", compressState.encoder) +
		"," + kvRaw("running", boolJSON(compressState.running != "")) +
		`,"done":` + strconv.FormatInt(done, 10) +
		`,"skipped":` + strconv.FormatInt(skipped, 10) +
		`,"failed":` + strconv.FormatInt(failed, 10) +
		`,"saved_bytes":` + strconv.FormatInt(saved, 10) + "}"
}
