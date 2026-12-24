package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"github.com/Eyevinn/hi264/pkg/decoder"
	"github.com/bluenviron/gortsplib/v5"
	"github.com/bluenviron/gortsplib/v5/pkg/base"
	"github.com/bluenviron/gortsplib/v5/pkg/description"
	"github.com/bluenviron/gortsplib/v5/pkg/format"
	"github.com/bluenviron/mediacommon/v2/pkg/codecs/h264"
	mp4codecs "github.com/bluenviron/mediacommon/v2/pkg/formats/mp4/codecs"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/mpegts"
	tscodecs "github.com/bluenviron/mediacommon/v2/pkg/formats/mpegts/codecs"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/pmp4"
	"github.com/pion/rtp"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// ---------------- records: FFmpeg capture ---------------------

// snapshotJpg returns a placeholder JPEG when real snapshot fails.
// It draws a 640x360 dark image with "NO SIGNAL" text so the user sees the failure is obvious.
func snapshotJpg() []byte {
	w, h := 640, 360
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	bg := color.RGBA{0x1a, 0x1a, 0x1a, 0xff}
	fg := color.RGBA{0xc0, 0xc0, 0xc0, 0xff}
	red := color.RGBA{0xaa, 0x2a, 0x2a, 0xff}
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, bg)
		}
	}
	// border
	for x := 0; x < w; x++ {
		img.Set(x, 0, red)
		img.Set(x, 1, red)
		img.Set(x, h-1, red)
		img.Set(x, h-2, red)
	}
	for y := 0; y < h; y++ {
		img.Set(0, y, red)
		img.Set(1, y, red)
		img.Set(w-1, y, red)
		img.Set(w-2, y, red)
	}
	// simple 5x7 pixel font for "NO SIGNAL"
	font := map[rune][]string{
		'N': {"10001", "11001", "10101", "10011", "10001", "10001", "10001"},
		'O': {"01110", "10001", "10001", "10001", "10001", "10001", "01110"},
		' ': {"00000", "00000", "00000", "00000", "00000", "00000", "00000"},
		'S': {"01111", "10000", "01110", "00001", "00001", "10001", "01110"},
		'I': {"01110", "00100", "00100", "00100", "00100", "00100", "01110"},
		'G': {"01110", "10001", "10000", "10111", "10001", "10001", "01110"},
		'A': {"01110", "10001", "10001", "11111", "10001", "10001", "10001"},
		'L': {"10000", "10000", "10000", "10000", "10000", "10000", "01111"},
	}
	text := "NO SIGNAL"
	scale := 4
	startX := (w - len(text)*(6*scale)) / 2
	startY := h/2 - (7*scale)/2
	for i, ch := range text {
		rows, ok := font[ch]
		if !ok {
			continue
		}
		ox := startX + i*6*scale
		for row, bits := range rows {
			for col, bit := range bits {
				if bit == '1' {
					for sy := 0; sy < scale; sy++ {
						for sx := 0; sx < scale; sx++ {
							img.Set(ox+col*scale+sx, startY+row*scale+sy, fg)
						}
					}
				}
			}
		}
	}
	var buf bytes.Buffer
	_ = jpeg.Encode(&buf, img, &jpeg.Options{Quality: 80})
	if buf.Len() > 0 {
		return buf.Bytes()
	}
	return []byte{0xff, 0xd8, 0xff, 0xe0, 0x00, 0x10, 0x4a, 0x46, 0x49, 0x46, 0x00, 0x01, 0x01, 0x00, 0x00, 0x01,
		0x00, 0x01, 0x00, 0x00, 0xff, 0xdb, 0x00, 0x43, 0x00, 0x08, 0x06, 0x06, 0x07, 0x06, 0x05, 0x08,
		0x07, 0x07, 0x07, 0x09, 0x09, 0x08, 0x0a, 0x0c, 0x14, 0x0d, 0x0c, 0x0b, 0x0b, 0x0c, 0x19, 0x12,
		0x13, 0x0f, 0x14, 0x1d, 0x1a, 0x1f, 0x1e, 0x1d, 0x1a, 0x1c, 0x1c, 0x20, 0x24, 0x2e, 0x27, 0x20,
		0x22, 0x2c, 0x23, 0x1c, 0x1c, 0x28, 0x37, 0x29, 0x2c, 0x30, 0x31, 0x33, 0x2f, 0x35, 0x39, 0x3c,
		0x38, 0x34, 0x34, 0x38, 0x3e, 0x3e, 0xfd, 0xdc, 0x00, 0x04, 0x01, 0x03, 0x02, 0x02, 0x03, 0x02,
		0x02, 0x03, 0x06, 0x08, 0x08, 0x06, 0x08, 0x0c, 0x0a, 0x0a, 0x0c, 0x1b, 0x11, 0x0c, 0x10, 0x1b,
		0x1f, 0x1a, 0x14, 0x0e, 0x1f, 0x20, 0x23, 0x1e, 0x23, 0x2f, 0x28, 0x24, 0x2f, 0x33, 0x34, 0x35,
		0x2b, 0x34, 0x2c, 0x3a, 0x3b, 0x3b, 0x40, 0x3c, 0x3b, 0x40, 0x40, 0x40, 0x40, 0x40, 0x40, 0x40,
		0x40, 0x40, 0x40, 0x40, 0x40, 0x40, 0x40, 0x40, 0xff, 0xc2, 0x00, 0x0b, 0x08, 0x00, 0x01, 0x00,
		0x01, 0x01, 0x01, 0x11, 0x00, 0xff, 0xc4, 0x00, 0x1f, 0x00, 0x00, 0x01, 0x05, 0x01, 0x02, 0x03,
		0x04, 0x05, 0xff, 0xda, 0x00, 0x08, 0x01, 0x01, 0x00, 0x00, 0x3f, 0x00, 0x93, 0xff, 0xd9}
}

// ensureDir creates dir (and parents) and reports failure so callers never
// silently write into a missing tree.
func ensureDir(dir string) error {
	if err := os.MkdirAll(dir, 0o750); err != nil {
		logIt(LWARN, "mkdir failed", map[string]string{"dir": dir, "error": err.Error()})
		return err
	}
	return nil
}

// writePlaceholderJpg writes the "NO SIGNAL" placeholder to dest.
func writePlaceholderJpg(dest string) error {
	return os.WriteFile(dest, snapshotJpg(), 0o640)
}

// cameraByID resolves camN to its config entry (nil when out of range).
func cameraByID(app *App, camID string) (*CameraCfg, int) {
	if app == nil || app.cfg == nil {
		return nil, -1
	}
	idx := -1
	if strings.HasPrefix(camID, "cam") {
		if n, err := strconv.Atoi(strings.TrimPrefix(camID, "cam")); err == nil {
			idx = n
		}
	}
	if idx < 0 || idx >= len(app.cfg.Cameras) {
		return nil, -1
	}
	return &app.cfg.Cameras[idx], idx
}

// isJPEG reports whether fetched bytes look like a JPEG (magic or content type).
func isJPEG(data []byte, ctype string) bool {
	if len(data) > 2 && data[0] == 0xff && data[1] == 0xd8 {
		return true
	}
	ct := strings.ToLower(ctype)
	return ct == "" || strings.Contains(ct, "jpeg") || strings.Contains(ct, "image")
}

// fetchSnapshotWithAuth GETs url with digest then basic auth (size-capped).
// The timeout bounds the whole call: a slow digest challenge must not leave a
// second full timeout for the basic retry.
func fetchSnapshotWithAuth(url, user, pass string, timeout time.Duration) ([]byte, string, error) {
	var deadline = time.Now().Add(timeout)
	if data, ctype, err := httpGetDigest(url, user, pass, timeout); err == nil && len(data) > 2 && isJPEG(data, ctype) {
		return data, ctype, nil
	}
	var remaining = time.Until(deadline)
	if remaining <= 0 {
		return nil, "", fmt.Errorf("snapshot fetch timeout")
	}
	ctx, cancel := context.WithTimeout(context.Background(), remaining)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", url, nil)
	req.SetBasicAuth(user, pass)
	client := &http.Client{Timeout: remaining}
	resp, err := client.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, "", fmt.Errorf("basic status %d", resp.StatusCode)
	}
	b, berr := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if berr != nil {
		return nil, "", berr
	}
	return b, resp.Header.Get("Content-Type"), nil
}

// snapshotCandidates returns the common HTTP snapshot URLs for a camera IP.
func snapshotCandidates(ip string) []string {
	if ip == "" {
		return nil
	}
	return []string{
		"http://" + ip + "/onvif/snapshot",
		"http://" + ip + "/snapshot.jpg",
		"http://" + ip + "/image.jpg",
		"http://" + ip + "/stream/snapshot.jpg",
		"http://" + ip + ":80/snapshot.jpg",
		"http://" + ip + ":8800/snapshot.jpg",
	}
}

// rtspProtoFor maps a transport name to a gortsplib protocol (default TCP).
func rtspProtoFor(transport string) *gortsplib.Protocol {
	p := gortsplib.ProtocolTCP
	if strings.EqualFold(strings.TrimSpace(transport), "udp") {
		p = gortsplib.ProtocolUDP
	}
	return &p
}

// newRTSPClient builds a gortsplib client with bounded timeouts and an
// explicit transport (TCP unless udp is requested).
func newRTSPClient(u *base.URL, transport string) gortsplib.Client {
	dialer := &net.Dialer{Timeout: 10 * time.Second}
	return gortsplib.Client{
		Scheme:       u.Scheme,
		Host:         u.Host,
		Protocol:     rtspProtoFor(transport),
		ReadTimeout:  10 * time.Second,
		WriteTimeout: 10 * time.Second,
		DialContext:  dialer.DialContext,
	}
}

// rtspOpTimeout caps one blocking RTSP operation (Describe/Setup/Play) so a
// hung camera cannot pin the caller: the op runs async and the first result
// or the timeout wins. NOTE: the op itself is not cancellable in gortsplib
// v5 (no ctx param); the timeout only bounds the wait, the client is closed
// by the caller afterwards.
func rtspOpTimeout(timeout time.Duration, op func() error) error {
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	done := make(chan error, 1)
	go func() { done <- op() }()
	select {
	case err := <-done:
		return err
	case <-time.After(timeout):
		return fmt.Errorf("rtsp operation timeout after %s", timeout)
	}
}

// recordingsSource returns the stream URL to use for recording a camera. When
// go2rtc is running, its re-broadcast endpoint (rtsp://127.0.0.1:<port>/camN) is
// used so recording does NOT open an extra direct RTSP connection to the camera;
// otherwise it falls back to the camera's own rtsp_url.
func recordingsSource(app *App, cam *CameraCfg, camID string) string {
	if getStreamCmd() != nil {
		return fmt.Sprintf("rtsp://127.0.0.1:%d/%s", app.cfg.Stream.RtspPort, camID)
	}
	return cam.RtspURL
}

// ---------------- records: rolling video buffer ----------------

// BuffSeg is a single completed recording segment in the rolling buffer.
type BuffSeg struct {
	path  string
	start int64
}

// CameraBuffer holds the rolling ring-buffer state for one camera stream.
type CameraBuffer struct {
	camID  string
	cam    *CameraCfg
	dir    string
	segSec int
	maxSeg int
	// pinKeep is the segment budget retained while a clip assembly is pinned:
	// enough to cover the whole window assembleClip may ask for, so pruning can
	// continue without deleting under an active assembly.
	pinKeep int
	mu      sync.Mutex
	segs    []BuffSeg
	run     int
	pins    int
}

var bufMtx sync.Mutex
var bufMap = map[string]*CameraBuffer{}

// manualRecState holds an ongoing manual video recording (toggle start/stop)
type manualRecState struct {
	cancel context.CancelFunc
	dest   string
	tmp    string
	start  int64
	id     string
	// errMsg is the latest capture error (connection lost, writer failure),
	// exposed by the record status API so the UI can show a dead recording
	// instead of a truthful-looking "recording" badge for 30 minutes.
	errMsg string
	// done is closed once manualRecordLoop has flushed and closed its writer,
	// so stopManualRecord waits for the flush instead of guessing with a sleep.
	done chan struct{}
}

// setManualRecError records the latest capture error for status reporting.
// Callers hold no lock; the manualRecMtx guards the field.
func (st *manualRecState) setManualRecError(msg string) {
	if st == nil {
		return
	}
	manualRecMtx.Lock()
	st.errMsg = msg
	manualRecMtx.Unlock()
}

var manualRecMtx sync.Mutex
var manualRecMap = map[string]*manualRecState{}

func cameraBuffer(camID string) *CameraBuffer {
	bufMtx.Lock()
	defer bufMtx.Unlock()
	b, ok := bufMap[camID]
	if !ok {
		b = &CameraBuffer{camID: camID}
		bufMap[camID] = b
	}
	return b
}

// pin keeps the ring from pruning below pinKeep. clip assembly pins for its
// whole run, and collectDetection pins as soon as an event is accepted: the
// snapshot chain can fall back to native/RTSP sources and take several
// seconds, and without this early pin the watcher would prune the segments
// covering the event before assembleClip ever sees them.
func (b *CameraBuffer) pin() {
	b.mu.Lock()
	b.pins++
	b.mu.Unlock()
}

func (b *CameraBuffer) unpin() {
	b.mu.Lock()
	if b.pins > 0 {
		b.pins--
	}
	b.mu.Unlock()
}

// bufferBaseDir resolves where the rolling buffer lives. When record.buffer_dir is
// set it is used verbatim; otherwise we prefer a RAM-backed tmpfs so the
// continuously-recycled segments never write to durable flash. The default
// directory includes the port and a hash of data_dir so two instances on the
// same host never share (and RemoveAll) each other's ring.
func bufferBaseDir(app *App) string {
	if app.cfg.Record.BufferDir != "" {
		return app.cfg.Record.BufferDir
	}
	var tag = fmt.Sprintf("%d", app.cfg.Server.Port)
	if app.cfg.Server.DataDir != "" {
		var sum = sha256.Sum256([]byte(app.cfg.Server.DataDir))
		tag += "-" + hex.EncodeToString(sum[:4])
	}
	if _, e := os.Stat("/dev/shm"); e == nil {
		return "/dev/shm/taponvr/" + tag + "/buffer"
	}
	return app.cfg.Server.DataDir + "/buffer"
}

// buffersStart launches one background recorder + watcher per buffer-mode camera.
func buffersStart(app *App) {
	if app.cfg.Record.Mode != "buffer" {
		return
	}
	var base = bufferBaseDir(app)
	for i := range app.cfg.Cameras {
		var cam = &app.cfg.Cameras[i]
		if !cam.Enabled || cam.RtspURL == "" {
			continue
		}
		var camID = fmt.Sprintf("cam%d", i)
		var b = cameraBuffer(camID)
		b.cam = cam
		b.dir = base + "/" + camID
		var seg = app.cfg.Record.PreDetection / 4
		if seg < 1 {
			seg = 1
		}
		if seg > 5 {
			seg = 5
		}
		b.segSec = seg
		b.maxSeg = (app.cfg.Record.PreDetection / seg) + 3
		// While a clip assembly is running we must retain the whole window it
		// may ask for: pre-roll + post-detection + assembleClip's safety waits
		// (up to ~120s while the camera reports the detection as active).
		b.pinKeep = ((app.cfg.Record.PreDetection + app.cfg.Record.PostDetection + 150) / seg) + 3
		// The ring is disposable: drop stale segments from a previous run so
		// fresh run/segIdx numbering can't collide with (and truncate) them.
		_ = os.RemoveAll(b.dir)
		// Directory creation lives in bufferRecorder (which retries forever):
		// a transient failure here must not permanently disable this camera's
		// pre-roll until the next restart.
		go bufferRecorder(app, b)
		go bufferWatcher(b)
	}
}

// tsSegmentWriter writes a single MPEG-TS segment file (video-only, no audio transcode).
// mu serializes the gortsplib RTP callback against teardown: the writer is
// closed from another goroutine and a packet in flight must not touch a closed
// bufio.Writer/File.
type tsSegmentWriter struct {
	mu           sync.Mutex
	f            *os.File
	b            *bufio.Writer
	w            *mpegts.Writer
	track        *mpegts.Track
	dtsExtractor *h264.DTSExtractor
	sps          []byte
	pps          []byte
}

func newTsSegmentWriter(path string, sps, pps []byte) (*tsSegmentWriter, error) {
	return newTsSegmentWriterOpt(path, sps, pps, false)
}

// newTsSegmentWriterOpt opens a TS writer, optionally appending to an existing
// file. Manual recordings reconnect by appending a fresh TS stream (PAT/PMT +
// new timestamps) to the same file: MPEG-TS is designed to be concatenated.
func newTsSegmentWriterOpt(path string, sps, pps []byte, appendMode bool) (*tsSegmentWriter, error) {
	var flags = os.O_CREATE | os.O_WRONLY | os.O_TRUNC
	if appendMode {
		flags = os.O_CREATE | os.O_WRONLY | os.O_APPEND
	}
	f, err := os.OpenFile(path, flags, 0o640)
	if err != nil {
		return nil, err
	}
	b := bufio.NewWriter(f)
	track := &mpegts.Track{Codec: &tscodecs.H264{}}
	w := &mpegts.Writer{W: b, Tracks: []*mpegts.Track{track}}
	if err := w.Initialize(); err != nil {
		f.Close()
		return nil, err
	}
	return &tsSegmentWriter{f: f, b: b, w: w, track: track, sps: sps, pps: pps}, nil
}

// segmentWarnAt limits segmentWriteFailed to one log line a minute: segments
// follow each other every few seconds.
var segmentWarnAt atomic.Int64

// segmentWriteFailed reports footage lost to a write error (buffer or data disk
// full, most often).
func segmentWriteFailed(err error) {
	var now, last = time.Now().Unix(), segmentWarnAt.Load()
	if now-last >= 60 && segmentWarnAt.CompareAndSwap(last, now) {
		logIt(LWARN, "recording segment not fully written", map[string]string{"error": err.Error(), "hint": "disk full? the pre-event buffer lives in /dev/shm unless record.buffer_dir is set"})
	}
}

func (s *tsSegmentWriter) close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.b != nil {
		if err := s.b.Flush(); err != nil {
			segmentWriteFailed(err)
		}
		s.b = nil
	}
	if s.f != nil {
		_ = s.f.Close()
		s.f = nil
	}
}

func (s *tsSegmentWriter) writeH264(au [][]byte, pts int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.f == nil || s.b == nil {
		return nil // already closed
	}
	var filtered [][]byte
	idrPresent := false
	nonIDRPresent := false
	for _, nalu := range au {
		if len(nalu) == 0 {
			continue
		}
		typ := h264.NALUType(nalu[0] & 0x1F)
		switch typ {
		case h264.NALUTypeSPS:
			s.sps = nalu
			continue
		case h264.NALUTypePPS:
			s.pps = nalu
			continue
		case h264.NALUTypeIDR:
			idrPresent = true
		case h264.NALUTypeNonIDR:
			nonIDRPresent = true
		}
		filtered = append(filtered, nalu)
	}
	au = filtered
	if au == nil || (!idrPresent && !nonIDRPresent) {
		return nil
	}
	if idrPresent && s.sps != nil && s.pps != nil {
		au = append([][]byte{s.sps, s.pps}, au...)
	}
	if s.dtsExtractor == nil {
		if !idrPresent {
			return nil
		}
		s.dtsExtractor = &h264.DTSExtractor{}
		s.dtsExtractor.Initialize()
	}
	dts, err := s.dtsExtractor.Extract(au, pts)
	if err != nil {
		return err
	}
	return s.w.WriteH264(s.track, pts, dts, au)
}

// bufferRecorder continuously writes the live RTSP stream as MPEG-TS segments (Go, no ffmpeg).
// Audio is dropped (PCMA cannot be muxed cleanly without AAC transcode).
func bufferRecorder(app *App, b *CameraBuffer) {
	var viaRelay bool
	var relayLost time.Time
	for {
		b.mu.Lock()
		b.run++
		run := b.run
		b.mu.Unlock()

		if err := ensureDir(b.dir); err != nil {
			logIt(LWARN, "recording buffer dir unavailable, retrying", map[string]string{"camera": b.camID, "error": err.Error()})
			time.Sleep(3 * time.Second)
			continue
		}
		// Asked at every connection: go2rtc may have started or died since. A
		// restarting go2rtc gets a moment before the camera is asked directly.
		if getStreamCmd() != nil {
			viaRelay, relayLost = true, time.Time{}
		} else if viaRelay {
			if relayLost.IsZero() {
				relayLost = time.Now()
			}
			if time.Since(relayLost) < bufferRelayGrace {
				time.Sleep(time.Second)
				continue
			}
			viaRelay = false
		}
		var src = recordingsSource(app, b.cam, b.camID)
		u, err := base.ParseURL(src)
		if err != nil {
			logIt(LWARN, "recording start failed", map[string]string{"camera": b.camID, "error": err.Error()})
			time.Sleep(3 * time.Second)
			continue
		}
		c := newRTSPClient(u, app.cfg.Detection.RTSP.Transport)
		if err := rtspOpTimeout(10*time.Second, func() error { return c.Start() }); err != nil {
			logIt(LWARN, "recording start failed", map[string]string{"camera": b.camID, "error": err.Error()})
			time.Sleep(3 * time.Second)
			continue
		}
		var desc *description.Session
		derr := rtspOpTimeout(10*time.Second, func() error {
			d, _, e := c.Describe(u)
			if e == nil {
				desc = d
			}
			return e
		})
		if derr != nil {
			c.Close()
			logIt(LWARN, "recording describe failed", map[string]string{"camera": b.camID, "error": derr.Error()})
			time.Sleep(3 * time.Second)
			continue
		}
		var forma *format.H264
		medi := desc.FindFormat(&forma)
		if medi == nil {
			c.Close()
			logIt(LWARN, "recording no H264", map[string]string{"camera": b.camID})
			time.Sleep(3 * time.Second)
			continue
		}
		rtpDec, err := forma.CreateDecoder()
		if err != nil {
			c.Close()
			logIt(LWARN, "recording decoder failed", map[string]string{"camera": b.camID, "error": err.Error()})
			time.Sleep(3 * time.Second)
			continue
		}
		// segment state: segMu guards segWriter/segStart between the RTP
		// callback goroutine and teardown below (pointer race).
		var segIdx int
		var segMu sync.Mutex
		var segWriter *tsSegmentWriter
		var segStart time.Time
		var sps, pps = forma.SPS, forma.PPS
		segGet := func() (*tsSegmentWriter, time.Time) {
			segMu.Lock()
			defer segMu.Unlock()
			return segWriter, segStart
		}
		openSegment := func() error {
			segMu.Lock()
			defer segMu.Unlock()
			if segWriter != nil {
				segWriter.close()
				segWriter = nil
			}
			path := fmt.Sprintf("%s/%d_%05d.ts", b.dir, run, segIdx)
			w, err := newTsSegmentWriter(path, sps, pps)
			if err != nil {
				// Leave segWriter nil: writing to the closed old writer would
				// silently drop every packet until the next successful rotation.
				return err
			}
			segWriter = w
			segStart = time.Now()
			if sps != nil {
				w.sps = sps
			}
			if pps != nil {
				w.pps = pps
			}
			segIdx++
			return nil
		}
		closeSegment := func() {
			segMu.Lock()
			w := segWriter
			segWriter = nil
			segMu.Unlock()
			if w != nil {
				w.close()
			}
		}
		if err := openSegment(); err != nil {
			c.Close()
			logIt(LWARN, "recording segment open failed", map[string]string{"camera": b.camID, "error": err.Error()})
			time.Sleep(2 * time.Second)
			continue
		}
		if serr := rtspOpTimeout(10*time.Second, func() error {
			_, e := c.Setup(desc.BaseURL, medi, 0, 0)
			return e
		}); serr != nil {
			closeSegment()
			c.Close()
			logIt(LWARN, "recording setup failed", map[string]string{"camera": b.camID, "error": serr.Error()})
			time.Sleep(2 * time.Second)
			continue
		}
		c.OnPacketRTP(medi, forma, func(pkt *rtp.Packet) {
			pts, ok := c.PacketPTS(medi, pkt)
			if !ok {
				return
			}
			au, _, err := rtpDec.Decode2(pkt)
			if err != nil {
				return
			}
			// rotate segment on wall-clock segSec
			_, start := segGet()
			var segAge = time.Since(start)
			if segAge >= time.Duration(b.segSec)*time.Second {
				// only rotate on IDR to keep segments decodable
				hasIDR := false
				for _, nalu := range au {
					if len(nalu) == 0 {
						continue
					}
					if h264.NALUType(nalu[0]&0x1F) == h264.NALUTypeIDR {
						hasIDR = true
						break
					}
				}
				if hasIDR {
					if oerr := openSegment(); oerr != nil {
						logIt(LWARN, "recording segment rotate failed", map[string]string{"camera": b.camID, "error": oerr.Error()})
					}
				} else if segAge >= 3*time.Duration(b.segSec)*time.Second {
					// No IDR for 3 windows (very long GOP): force-rotate to
					// bound tmpfs growth. The new segment stays empty until
					// the next IDR arrives.
					logIt(LDEBUG, "recording force-rotate (no IDR)", map[string]string{"camera": b.camID})
					if oerr := openSegment(); oerr != nil {
						logIt(LWARN, "recording segment rotate failed", map[string]string{"camera": b.camID, "error": oerr.Error()})
					}
				}
			}
			w, _ := segGet()
			if w != nil {
				_ = w.writeH264(au, pts)
			}
		})
		if perr := rtspOpTimeout(10*time.Second, func() error {
			_, e := c.Play(nil)
			return e
		}); perr != nil {
			closeSegment()
			c.Close()
			logIt(LWARN, "recording play failed", map[string]string{"camera": b.camID, "error": perr.Error()})
			time.Sleep(2 * time.Second)
			continue
		}
		logIt(LINFO, "recording started", map[string]string{"camera": b.camID, "run": strconv.Itoa(run)})
		var stopWatch = bufferWatchSource(app, b, src, &c)
		err = c.Wait()
		stopWatch()
		closeSegment()
		c.Close()
		logIt(LINFO, "recording stopped", map[string]string{"camera": b.camID, "run": strconv.Itoa(run), "error": fmt.Sprintf("%v", err)})
		time.Sleep(2 * time.Second)
	}
}

// bufferSourceCheck is how often a recorder connected straight to the camera
// looks for go2rtc. Var so tests can shorten it.
var bufferSourceCheck = 30 * time.Second

// bufferRelayGrace is how long a recorder waits for go2rtc to come back before
// connecting straight to the camera. Var so tests can shorten it.
var bufferRelayGrace = 15 * time.Second

// bufferWatchSource ends the session of a recorder connected straight to the
// camera once go2rtc runs, so that it reconnects through it: cameras accept few
// connections. It waits for the clip being assembled, if any, since switching
// leaves a short gap. The returned function stops the watch.
func bufferWatchSource(app *App, b *CameraBuffer, src string, c *gortsplib.Client) func() {
	var ctx, stop = context.WithCancel(context.Background())
	go func() {
		var t = time.NewTicker(bufferSourceCheck)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
			// The other way round, the lost relay ends the session by itself.
			if getStreamCmd() == nil || recordingsSource(app, b.cam, b.camID) == src {
				continue
			}
			b.mu.Lock()
			var busy = b.pins > 0
			b.mu.Unlock()
			if busy || !probeRelay(b.camID, app.cfg.Stream.RtspPort) {
				continue
			}
			logIt(LINFO, "go2rtc is back: recording through it again", map[string]string{"camera": b.camID})
			c.Close()
			return
		}
	}()
	return stop
}

// bufferWatcher tracks new segments in delivery order and prunes the oldest so
// the ring stays bounded to roughly pre_detection seconds.
func bufferWatcher(b *CameraBuffer) {
	for {
		time.Sleep(400 * time.Millisecond)
		var entries, err = os.ReadDir(b.dir)
		if err != nil {
			continue
		}
		b.mu.Lock()
		for _, e := range entries {
			if !strings.HasSuffix(e.Name(), ".ts") {
				continue
			}
			var p = b.dir + "/" + e.Name()
			var have = false
			for _, s := range b.segs {
				if s.path == p {
					have = true
					break
				}
			}
			if !have {
				b.segs = append(b.segs, BuffSeg{path: p, start: time.Now().Unix()})
			}
		}
		// Prune the oldest segments (bound by count). While a clip is being
		// assembled (pins > 0) a bigger floor is kept so the segments that
		// assembly still needs are not deleted under it - but pruning must not
		// stop entirely: a long or stuck assembly would otherwise fill /dev/shm
		// until segment writes fail and recording silently drops.
		var keep = b.maxSeg
		if b.pins > 0 && b.pinKeep > keep {
			keep = b.pinKeep
		}
		for len(b.segs) > keep && len(b.segs) > 0 {
			_ = os.Remove(b.segs[0].path)
			b.segs = b.segs[1:]
		}
		b.mu.Unlock()
	}
}

// segmentEndTime returns the wall-clock time of the segment's last write. The
// running segment's mtime tracks "now"; a completed segment's mtime is its
// rotation time. Used to place buffer frames on the real timeline.
func segmentEndTime(path string) time.Time {
	if s, e := os.Stat(path); e == nil {
		return s.ModTime()
	}
	return time.Now()
}

// segmentEnd returns the wall-clock end time of a segment file (when its last
// bytes were written), used to place it on the recording timeline.
func segmentEnd(path string) int64 {
	return segmentEndTime(path).Unix()
}

// assembleClip joins the pre-event buffer window with the post-event footage
// into a single clip. Runs in the background; the clip is written to `out` and
// clipPending tracks detections whose buffer-mode clip is being assembled
// right now (assembleClip runs async after the post window). The UI shows a
// "assembling…" indicator instead of a dead Video button.
var clipPendingMtx sync.Mutex
var clipPending = map[string]bool{}

func markClipPending(id string) {
	if id == "" {
		return
	}
	clipPendingMtx.Lock()
	clipPending[id] = true
	clipPendingMtx.Unlock()
}

func unmarkClipPending(id string) {
	if id == "" {
		return
	}
	clipPendingMtx.Lock()
	delete(clipPending, id)
	clipPendingMtx.Unlock()
}

func isClipPending(id string) bool {
	clipPendingMtx.Lock()
	defer clipPendingMtx.Unlock()
	return clipPending[id]
}

// ---------------- records: bounded clip assembly pool -------------
//
// assembleClip runs async per detection and each instance pins the ring buffer
// plus tmpfs budget for up to ~2min. The pool bounds concurrent assemblies to
// 4; overflow waits in a bounded pending queue (cap 16) and is dropped with a
// WARN once the queue is full so a detection storm can't exhaust RAM.
var (
	clipPoolMtx    sync.Mutex
	clipPool       chan struct{}
	clipQueueDepth int64 // atomic: assemblies waiting for a pool slot
	clipRunning    int64 // atomic: assemblies holding a pool slot
	clipDropped    int64 // atomic: assemblies dropped (pending overflow)
)

// Clip/event recording jobs are tracked so graceful shutdown can wait for the
// files and DB rows to be finalized before closing the database. clipsSealed
// prevents a late Add racing Wait (WaitGroup forbids Add after Wait starts).
var (
	clipJobMtx  sync.Mutex
	clipJobWG   sync.WaitGroup
	clipsSealed bool
)

// clipJobStart registers one recording job. False when shutdown has sealed the
// tracker: the caller must not start new work.
func clipJobStart() bool {
	clipJobMtx.Lock()
	defer clipJobMtx.Unlock()
	if clipsSealed {
		return false
	}
	clipJobWG.Add(1)
	return true
}

func clipJobDone() { clipJobWG.Done() }

// waitClipJobs waits up to timeout for running clip/event recordings. It seals
// the tracker first so no new job can start behind the wait.
func waitClipJobs(timeout time.Duration) {
	clipJobMtx.Lock()
	clipsSealed = true
	clipJobMtx.Unlock()
	var done = make(chan struct{})
	go func() {
		clipJobWG.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(timeout):
		logIt(LWARN, "shutdown: clip jobs still running", map[string]string{"timeout_s": strconv.Itoa(int(timeout.Seconds()))})
	}
}

const (
	clipPoolSize   = 4
	clipMaxPending = 16
)

func clipPoolInit() chan struct{} {
	clipPoolMtx.Lock()
	defer clipPoolMtx.Unlock()
	if clipPool == nil {
		clipPool = make(chan struct{}, clipPoolSize)
	}
	return clipPool
}

// clipPoolTryAcquire takes a pool slot without blocking. True = caller owns
// a slot and must call clipPoolRelease when done.
func clipPoolTryAcquire() bool {
	p := clipPoolInit()
	select {
	case p <- struct{}{}:
		atomic.AddInt64(&clipRunning, 1)
		return true
	default:
		return false
	}
}

// clipPoolRelease returns a previously acquired slot.
func clipPoolRelease() {
	clipPoolMtx.Lock()
	p := clipPool
	clipPoolMtx.Unlock()
	if p == nil {
		return
	}
	select {
	case <-p:
		atomic.AddInt64(&clipRunning, -1)
	default:
	}
}

// clipStats reports (pending queue depth, running assemblies, total dropped)
// for the status API.
func clipStats() (queue, running, dropped int64) {
	return atomic.LoadInt64(&clipQueueDepth),
		atomic.LoadInt64(&clipRunning),
		atomic.LoadInt64(&clipDropped)
}

// clipAssembleAsync runs assembleClip under the bounded pool: fast path takes
// a slot immediately; overflow waits for a slot while pending <= 16, and is
// dropped with a WARN beyond that. pinHeld transfers ownership of the event
// pin taken by collectDetection to the assembly goroutine (released here if
// the assembly is dropped, otherwise by assembleClip).
func clipAssembleAsync(app *App, b *CameraBuffer, detID string, out string, eventT int64, pinHeld bool) {
	if !clipJobStart() {
		if pinHeld {
			b.unpin()
		}
		return
	}
	if clipPoolTryAcquire() {
		go func() {
			defer clipJobDone()
			defer clipPoolRelease()
			assembleClip(app, b, detID, out, eventT, pinHeld)
		}()
		return
	}
	pending := atomic.AddInt64(&clipQueueDepth, 1)
	if pending > clipMaxPending {
		atomic.AddInt64(&clipQueueDepth, -1)
		atomic.AddInt64(&clipDropped, 1)
		clipJobDone()
		if pinHeld {
			b.unpin()
		}
		logIt(LWARN, "clip assembly dropped (pool saturated)", map[string]string{"id": detID, "pending": strconv.FormatInt(pending, 10)})
		llmNoteReady(app, detID, llmNeedClip)
		return
	}
	go func() {
		defer clipJobDone()
		p := clipPoolInit()
		p <- struct{}{} // block until a slot frees
		atomic.AddInt64(&clipQueueDepth, -1)
		atomic.AddInt64(&clipRunning, 1)
		defer clipPoolRelease()
		assembleClip(app, b, detID, out, eventT, pinHeld)
	}()
}

// the detection row updated on success. `eventT` is the wall-clock detection
// time so the pre-roll is measured against the true event, not assembly time.
// While the camera reports the detection as active, the post-detection timer
// does not start - it begins only once the camera sends an inactive event.
func assembleClip(app *App, b *CameraBuffer, detID string, out string, eventT int64, pinHeld bool) {
	// Runs last (after the clip path is stored), on every exit path.
	defer llmNoteReady(app, detID, llmNeedClip)
	markClipPending(detID)
	defer unmarkClipPending(detID)
	var preSec = int64(app.cfg.Record.PreDetection)
	var afterSec = int64(app.cfg.Record.PostDetection)
	var preStart = eventT - preSec
	var segSec = int64(b.segSec)

	// pinHeld means collectDetection already pinned the ring before capturing
	// snapshots, so the event window survived that delay; take ownership of it.
	// Otherwise (legacy callers) pin now for the duration of the assembly.
	if !pinHeld {
		b.pin()
	}
	defer b.unpin()

	// If the camera is still reporting the detection as active, defer the
	// post-detection countdown until it becomes inactive.
	var wasActive = false
	for {
		// Abort early if the detection was deleted meanwhile (cancellable
		// wait): no point holding the pin and tmpfs budget for a dead row.
		if cur, derr := getDetection(app.db, detID); derr == nil && cur == nil {
			logIt(LINFO, "clip discarded (detection deleted while waiting)", map[string]string{"id": detID})
			return
		}
		if !camIsActive(b.camID) {
			break
		}
		wasActive = true
		// safety: don't wait forever if camera never sends inactive (e.g. only true events)
		if time.Now().Unix()-eventT > 90 {
			break
		}
		time.Sleep(250 * time.Millisecond)
	}
	var afterStop int64
	if wasActive {
		afterStop = time.Now().Unix() + afterSec
	} else {
		afterStop = eventT + afterSec
	}
	// Extend with any grouped detections: if a new ONVIF event arrived while
	// still recording (now < activeRec.endAt), use the extended end time.
	if rec := getActiveRec(b.camID); rec != nil && rec.id == detID {
		if rec.endAt > afterStop {
			afterStop = rec.endAt
		}
	}

	// Wait until the post-event footage has been recorded, plus one extra
	// segment so the segment overlapping `afterStop` is complete.
	// Poll for extensions: while a new raw event extends the recording,
	// the activeRec.endAt moves forward and we keep waiting.
	var waitUntil = afterStop + segSec
	for {
		// check for extension from grouped events
		if rec := getActiveRec(b.camID); rec != nil && rec.id == detID {
			if rec.endAt+segSec > waitUntil {
				waitUntil = rec.endAt + segSec
				afterStop = rec.endAt
				// also update DB ended_at if it drifted (e.g. active wait)
				if _, err := app.db.db.Exec("UPDATE detections SET ended_at=? WHERE id=?", afterStop, detID); err != nil {
					logIt(LWARN, "db extend failed", map[string]string{"error": err.Error()})
				}
			}
		}
		// if motion becomes active again during the post window, defer post until it clears
		if camIsActive(b.camID) {
			var cand = time.Now().Unix() + afterSec + segSec
			if cand > waitUntil {
				waitUntil = cand
				afterStop = cand - segSec
				if _, err := app.db.db.Exec("UPDATE detections SET ended_at=? WHERE id=?", afterStop, detID); err != nil {
					logIt(LWARN, "db extend failed", map[string]string{"error": err.Error()})
				}
				// also bump activeRec so further extensions still work
				activeRecMtx.Lock()
				if r := activeRecMap[b.camID]; r != nil && r.id == detID {
					r.endAt = afterStop
					r.lastAt = time.Now().Unix()
				}
				activeRecMtx.Unlock()
			}
			// safety: don't wait forever if camera stays active
			if time.Now().Unix()-eventT > 120 {
				break
			}
		}
		if time.Now().Unix() >= waitUntil {
			break
		}
		// Cancellable wait: abort if the detection was deleted meanwhile.
		if cur, derr := getDetection(app.db, detID); derr == nil && cur == nil {
			logIt(LINFO, "clip discarded (detection deleted while waiting)", map[string]string{"id": detID})
			clearActiveRec(b.camID, detID)
			return
		}
		time.Sleep(250 * time.Millisecond)
	}
	// Recording window finished; clear grouping state so next detection starts a new clip.
	clearActiveRec(b.camID, detID)

	// Select full segments that overlap the [preStart, afterStop] window.
	// A segment ending at `end` covers roughly [end-segSec, end]: the upper
	// bound admits one extra segment so the tail footage assembleClip waited
	// for (until afterStop+segSec) is actually included in the clip.
	var chosen []string
	b.mu.Lock()
	for _, s := range b.segs {
		var end = segmentEnd(s.path)
		if end >= preStart-segSec && end <= afterStop+int64(b.segSec) {
			chosen = append(chosen, s.path)
		}
	}
	b.mu.Unlock()
	if len(chosen) == 0 {
		// The requested window is no longer in the ring: the recorder or
		// go2rtc was reconnecting, or (on older builds) assembly started after
		// the window had been pruned. Keep the retained segments so the
		// detection still gets playable footage instead of quietly ending up
		// with an empty clip_path and a dead "Video" button.
		b.mu.Lock()
		var avail = append([]BuffSeg(nil), b.segs...)
		b.mu.Unlock()
		logIt(LWARN, "clip window missing from buffer, using retained segments", map[string]string{
			"id": detID, "camera": b.camID,
			"window_start": strconv.FormatInt(preStart, 10),
			"window_end":   strconv.FormatInt(afterStop, 10),
			"segments":     strconv.Itoa(len(avail)),
		})
		if len(avail) == 0 {
			logIt(LWARN, "clip skipped: recording buffer empty", map[string]string{"id": detID, "camera": b.camID})
			return
		}
		// Bound the fallback so a long pinKeep ring cannot turn one missing
		// window into a multi-minute clip.
		var maxSegs int
		if segSec > 0 {
			maxSegs = int((preSec+afterSec+30)/segSec) + 2
		}
		if maxSegs < 4 {
			maxSegs = 4
		}
		if len(avail) > maxSegs {
			avail = avail[len(avail)-maxSegs:]
		}
		for _, s := range avail {
			chosen = append(chosen, s.path)
		}
	}
	// Try to transmux TS segments to MP4 (browser playable), fallback to TS concat.
	// The TS fallback keeps the real .ts extension so the file is served as
	// video/mp2t instead of unreadable TS bytes in a .mp4.
	if err := transmuxTsSegmentsToMp4(context.Background(), chosen, out); err != nil {
		var tsOut string
		if i := strings.LastIndex(out, "."); i >= 0 {
			tsOut = out[:i] + ".ts"
		} else {
			tsOut = out + ".ts"
		}
		logIt(LWARN, "clip transmux failed, falling back to TS concat", map[string]string{"id": detID, "error": err.Error()})
		if err2 := concatTsSegments(chosen, tsOut); err2 != nil {
			_ = os.Remove(tsOut)
			_ = os.Remove(out)
			logIt(LWARN, "clip assemble failed", map[string]string{"id": detID, "segments": strconv.Itoa(len(chosen)), "error": err2.Error()})
			return
		}
		_ = os.Remove(out)
		out = tsOut
	}
	// The detection may have been deleted while we were recording (e.g. user
	// hit "delete all"): don't orphan a clip file with no DB row behind it.
	// A lookup *error* (transient SQLITE_BUSY/I/O) must not be treated as
	// "deleted": that would throw away a perfectly good clip while the row
	// still exists, leaving it with no media. Keep the file on error.
	if cur, derr := getDetection(app.db, detID); derr != nil {
		logIt(LWARN, "clip kept: detection lookup failed", map[string]string{"id": detID, "error": derr.Error()})
	} else if cur == nil {
		_ = os.Remove(out)
		logIt(LINFO, "clip discarded (detection deleted during recording)", map[string]string{"id": detID})
		return
	}
	logIt(LINFO, "clip assembled", map[string]string{"id": detID, "path": out, "segments": strconv.Itoa(len(chosen))})
	_ = dbSetClipPath(app.db, detID, out)
	// Refresh the cached total size now that the clip exists.
	if det, derr := getDetection(app.db, detID); derr == nil && det != nil {
		_ = dbSetSize(app.db, detID, detectionSize(det))
	}
	// Republish the full detection so MQTT subscribers receive the recording link.
	if det, derr := getDetection(app.db, detID); derr == nil && det != nil {
		mqttPublishDetection(det)
	}
	if s3UploadEnabled() {
		// Retry every file of the row, not just the clip: an earlier primary
		// snapshot upload may have failed, and marking uploaded=1 here used to
		// strand it forever. s3RetryOne resets the flag on any failure so the
		// hourly retry loop keeps trying.
		if det, derr := getDetection(app.db, detID); derr == nil && det != nil {
			if !s3RetryOne(app, det) {
				logIt(LWARN, "s3 upload pending after clip assembly", map[string]string{"id": detID})
			}
		}
	}
}

// clipContentType derives the S3/HTTP MIME type from the real file extension
// so a TS fallback (.ts) is never advertised as video/mp4.
func clipContentType(path string) string {
	if strings.HasSuffix(strings.ToLower(path), ".ts") {
		return "video/mp2t"
	}
	return "video/mp4"
}

// concatTsSegments concatenates TS files via io.Copy (MPEG-TS is designed for this).
func concatTsSegments(chosen []string, out string) error {
	fout, err := os.Create(out)
	if err != nil {
		return err
	}
	defer fout.Close()
	for _, p := range chosen {
		fin, err := os.Open(p)
		if err != nil {
			continue
		}
		if _, err := io.Copy(fout, fin); err != nil {
			fin.Close()
			return err
		}
		fin.Close()
	}
	return nil
}

// writePresentationAtomic writes an MP4 to a temporary sibling and renames it
// into place: a full disk or a crash mid-write must not leave a truncated file
// that the API then advertises as a valid clip.
func writePresentationAtomic(pres *pmp4.Presentation, out string) error {
	var tmp = out + ".tmp"
	fout, err := os.Create(tmp)
	if err != nil {
		return err
	}
	err = pres.Marshal(fout)
	if err == nil {
		// On disk before the caller deletes the footage it was made from.
		err = fout.Sync()
	}
	if err != nil {
		_ = fout.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := fout.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, out); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// transmuxRAMCap bounds the footage one transmux keeps in RAM. Event clips fit;
// a long manual recording continues in a temporary file next to the output.
// Var so tests can shrink it.
var transmuxRAMCap int64 = 64 << 20

// transmuxMaxPayload is the most footage one MP4 can hold: pmp4 writes 32-bit
// sizes and offsets, which would silently wrap around past 4 GiB. The margin
// leaves room for the header. Var so tests can shrink it.
var transmuxMaxPayload int64 = 4<<30 - 64<<20

// payloadSpool stores sample payloads until the MP4 is written: in RAM up to
// transmuxRAMCap, then in a temporary file.
type payloadSpool struct {
	dir  string // where the temporary file goes
	ram  int64
	f    *os.File
	w    *bufio.Writer
	size int64 // bytes written to f
}

// add stores p (not copied) and returns the function that reads it back, valid
// after flush and until close.
func (s *payloadSpool) add(p []byte) (func() ([]byte, error), error) {
	if s.f == nil {
		if s.ram+int64(len(p)) <= transmuxRAMCap {
			s.ram += int64(len(p))
			return func() ([]byte, error) { return p, nil }, nil
		}
		f, err := os.CreateTemp(s.dir, ".transmux-*.tmp")
		if err != nil {
			return nil, err
		}
		// Unlinked at once: a crash leaves nothing behind. close retries for
		// network shares that refuse to remove an open file.
		_ = os.Remove(f.Name())
		s.f, s.w = f, bufio.NewWriterSize(f, 1<<20)
	}
	if _, err := s.w.Write(p); err != nil {
		return nil, err
	}
	var f, off, n = s.f, s.size, len(p)
	s.size += int64(n)
	return func() ([]byte, error) {
		var b = make([]byte, n)
		_, err := f.ReadAt(b, off)
		return b, err
	}, nil
}

func (s *payloadSpool) flush() error {
	if s.w == nil {
		return nil
	}
	return s.w.Flush()
}

func (s *payloadSpool) close() {
	if s.f != nil {
		_ = s.f.Close()
		_ = os.Remove(s.f.Name())
	}
}

// transmuxTsSegmentsToMp4 reads H264 AUs from MPEG-TS segments and writes a single MP4 via pmp4.
// Video-only, no audio (PCMA dropped). Uses 90000 timescale, fixed frame duration.
// It never truncates: when the footage does not fit (disk full, more than an MP4
// can hold) or ctx is done, it fails and the caller keeps the TS.
func transmuxTsSegmentsToMp4(ctx context.Context, chosen []string, out string) error {
	type sample struct {
		pts     int64
		dts     int64
		isIDR   bool
		size    int
		payload func() ([]byte, error) // AVCC
	}
	var samples []sample
	var payloadBytes int64
	var spool = payloadSpool{dir: filepath.Dir(out)}
	defer spool.close()
	var failure error
	var sps, pps []byte
	// Collect all AUs from all segments in order
	for _, p := range chosen {
		f, err := os.Open(p)
		if err != nil {
			continue
		}
		r := &mpegts.Reader{R: f}
		if err := r.Initialize(); err != nil {
			f.Close()
			continue
		}
		// Find H264 track (first one)
		tracks := r.Tracks()
		var h264Track *mpegts.Track
		for _, t := range tracks {
			if _, ok := t.Codec.(*tscodecs.H264); ok {
				h264Track = t
				break
			}
		}
		if h264Track == nil {
			f.Close()
			continue
		}
		r.OnDataH264(h264Track, func(pts int64, dts int64, au [][]byte) error {
			var isIDR bool
			var size int
			for _, nalu := range au {
				if len(nalu) == 0 {
					continue
				}
				switch h264.NALUType(nalu[0] & 0x1F) {
				case h264.NALUTypeSPS: // SPS/PPS go in the MP4 header, not in the samples
					sps = append([]byte(nil), nalu...)
					continue
				case h264.NALUTypePPS:
					pps = append([]byte(nil), nalu...)
					continue
				case h264.NALUTypeIDR:
					isIDR = true
				}
				size += 4 + len(nalu)
			}
			if size == 0 {
				return nil
			}
			payloadBytes += int64(size)
			if payloadBytes > transmuxMaxPayload {
				failure = fmt.Errorf("recording too large for one MP4 file")
				return failure
			}
			if failure = ctx.Err(); failure != nil {
				return failure
			}
			// convert annexB AU to AVCC payload for MP4 (4-byte length prefix)
			var avcc = make([]byte, 0, size)
			for _, nalu := range au {
				if len(nalu) == 0 {
					continue
				}
				if t := h264.NALUType(nalu[0] & 0x1F); t == h264.NALUTypeSPS || t == h264.NALUTypePPS {
					continue
				}
				avcc = append(avcc, byte(len(nalu)>>24), byte(len(nalu)>>16), byte(len(nalu)>>8), byte(len(nalu)))
				avcc = append(avcc, nalu...)
			}
			get, serr := spool.add(avcc)
			if serr != nil {
				failure = fmt.Errorf("temporary file: %w", serr)
				return failure
			}
			samples = append(samples, sample{pts: pts, dts: dts, isIDR: isIDR, size: size, payload: get})
			return nil
		})
		// Read all packets (a segment still being written may end abruptly)
		for r.Read() == nil {
		}
		f.Close()
		if failure != nil {
			return failure
		}
	}
	if len(samples) == 0 {
		return fmt.Errorf("no H264 samples found")
	}
	if sps == nil || pps == nil {
		return fmt.Errorf("missing SPS/PPS")
	}
	if err := spool.flush(); err != nil {
		return fmt.Errorf("temporary file: %w", err)
	}
	// Build pmp4 samples with durations derived from DTS diff
	// Timescale 90000, assume 30fps fallback 3000 if no diff
	var pmp4Samples []*pmp4.Sample
	for i, s := range samples {
		var dur uint32 = 3000
		if i+1 < len(samples) {
			diff := samples[i+1].dts - s.dts
			if diff > 0 && diff < 90000 {
				dur = uint32(diff)
			} else if diff > 0 {
				// clamp large gaps (e.g., across segments) to 3000
				dur = 3000
			}
		}
		pmp4Samples = append(pmp4Samples, &pmp4.Sample{
			Duration:        dur,
			PTSOffset:       int32(s.pts - s.dts),
			IsNonSyncSample: !s.isIDR,
			PayloadSize:     uint32(s.size),
			GetPayload: func() ([]byte, error) {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				return s.payload()
			},
		})
	}
	pres := &pmp4.Presentation{
		Tracks: []*pmp4.Track{{
			ID:        1,
			TimeScale: 90000,
			Codec: &mp4codecs.H264{
				SPS: sps,
				PPS: pps,
			},
			Samples: pmp4Samples,
		}},
	}
	return writePresentationAtomic(pres, out)
}

// eventCaptureCap bounds the RAM used by an event-mode capture, whose duration
// is short by config: hitting it means a runaway window — truncate, don't OOM.
const eventCaptureCap = 512 << 20

// recordClipGo records the RTSP stream for `durSec` seconds directly to MP4 (event mode, no buffer).
func recordClipGo(src string, durSec int, out string) error {
	if src == "" || durSec <= 0 {
		return fmt.Errorf("bad src/duration")
	}
	u, err := base.ParseURL(src)
	if err != nil {
		return err
	}
	c := newRTSPClient(u, "")
	if err := rtspOpTimeout(10*time.Second, func() error { return c.Start() }); err != nil {
		return err
	}
	defer c.Close()
	var desc *description.Session
	if derr := rtspOpTimeout(10*time.Second, func() error {
		d, _, e := c.Describe(u)
		if e == nil {
			desc = d
		}
		return e
	}); derr != nil {
		return derr
	}
	var forma *format.H264
	medi := desc.FindFormat(&forma)
	if medi == nil {
		return fmt.Errorf("no H264")
	}
	rtpDec, err := forma.CreateDecoder()
	if err != nil {
		return err
	}
	if err := rtspOpTimeout(10*time.Second, func() error {
		_, e := c.Setup(desc.BaseURL, medi, 0, 0)
		return e
	}); err != nil {
		return err
	}
	type capSample struct {
		pts   int64
		dts   int64
		au    [][]byte
		isIDR bool
	}
	var samples []capSample
	var sps, pps = forma.SPS, forma.PPS
	var dtsExt *h264.DTSExtractor
	var mu sync.Mutex
	var payloadBytes int64
	var dropped int
	var done = make(chan error, 1)
	c.OnPacketRTP(medi, forma, func(pkt *rtp.Packet) {
		pts, ok := c.PacketPTS(medi, pkt)
		if !ok {
			return
		}
		au, _, err := rtpDec.Decode2(pkt)
		if err != nil {
			return
		}
		// capture sps/pps + DTS init/extract + append are a single critical
		// section: the timeout path reads samples/sps/pps/dtsExt under mu
		// after Close, so an in-flight callback must not touch them
		// concurrently.
		mu.Lock()
		for _, nalu := range au {
			switch h264.NALUType(nalu[0] & 0x1F) {
			case h264.NALUTypeSPS:
				sps = append([]byte(nil), nalu...)
			case h264.NALUTypePPS:
				pps = append([]byte(nil), nalu...)
			}
		}
		// filter empty
		hasVideo := false
		for _, nalu := range au {
			t := h264.NALUType(nalu[0] & 0x1F)
			if t == h264.NALUTypeIDR || t == h264.NALUTypeNonIDR {
				hasVideo = true
				break
			}
		}
		if !hasVideo {
			mu.Unlock()
			return
		}
		if dtsExt == nil {
			isIDR := false
			for _, nalu := range au {
				if h264.NALUType(nalu[0]&0x1F) == h264.NALUTypeIDR {
					isIDR = true
					break
				}
			}
			if !isIDR {
				mu.Unlock()
				return
			}
			dtsExt = &h264.DTSExtractor{}
			dtsExt.Initialize()
		}
		isIDR := h264.IsRandomAccess(au)
		var full = au
		if isIDR && sps != nil && pps != nil {
			// The extractor needs them; some cameras only send them in the SDP.
			full = append([][]byte{sps, pps}, au...)
		}
		dts, derr := dtsExt.Extract(full, pts)
		if derr != nil {
			// Damaged by packet loss: a made-up timestamp would break the
			// timing of the whole clip, a missing frame does not.
			dropped++
			mu.Unlock()
			return
		}
		// Bound retained samples: a runaway window truncates instead of
		// OOMing. A running counter avoids re-walking every retained sample
		// per packet.
		var auBytes int64
		for _, nalu := range au {
			auBytes += int64(len(nalu) + 4)
		}
		if payloadBytes+auBytes > eventCaptureCap {
			mu.Unlock()
			logIt(LWARN, "event capture truncated at payload cap", map[string]string{"cap_mb": "512"})
			return
		}
		payloadBytes += auBytes
		samples = append(samples, capSample{pts: pts, dts: dts, au: au, isIDR: isIDR})
		mu.Unlock()
	})
	if perr := rtspOpTimeout(10*time.Second, func() error {
		_, e := c.Play(nil)
		return e
	}); perr != nil {
		return perr
	}
	// wait duration or error
	go func() {
		done <- c.Wait()
	}()
	select {
	case <-time.After(time.Duration(durSec) * time.Second):
		c.Close()
	case err := <-done:
		if err != nil {
			return err
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if dropped > 0 {
		logIt(LWARN, "event capture: unreadable frames skipped", map[string]string{"frames": strconv.Itoa(dropped), "kept": strconv.Itoa(len(samples))})
	}
	if len(samples) == 0 {
		return fmt.Errorf("no samples captured")
	}
	if sps == nil || pps == nil {
		return fmt.Errorf("missing SPS/PPS")
	}
	var pmp4Samples []*pmp4.Sample
	for i, s := range samples {
		var dur uint32 = 3000
		if i+1 < len(samples) {
			diff := samples[i+1].dts - s.dts
			if diff > 0 && diff < 90000 {
				dur = uint32(diff)
			}
		}
		// AVCC payload
		var avcc []byte
		for _, nalu := range s.au {
			t := h264.NALUType(nalu[0] & 0x1F)
			if t == h264.NALUTypeSPS || t == h264.NALUTypePPS {
				continue
			}
			avcc = append(avcc, byte(len(nalu)>>24), byte(len(nalu)>>16), byte(len(nalu)>>8), byte(len(nalu)))
			avcc = append(avcc, nalu...)
		}
		if len(avcc) == 0 {
			continue
		}
		pl := avcc
		pmp4Samples = append(pmp4Samples, &pmp4.Sample{
			Duration:        dur,
			PTSOffset:       int32(s.pts - s.dts),
			IsNonSyncSample: !s.isIDR,
			PayloadSize:     uint32(len(pl)),
			GetPayload:      func() ([]byte, error) { return pl, nil },
		})
	}
	if len(pmp4Samples) == 0 {
		return fmt.Errorf("no video samples")
	}
	pres := &pmp4.Presentation{
		Tracks: []*pmp4.Track{{
			ID:        1,
			TimeScale: 90000,
			Codec: &mp4codecs.H264{
				SPS: sps,
				PPS: pps,
			},
			Samples: pmp4Samples,
		}},
	}
	return writePresentationAtomic(pres, out)
}

// grabSnapshotNative takes a JPEG via the cached ONVIF GetSnapshotUri + HTTP
// Digest. It never triggers ONVIF discovery (snapshotWarmupStart does that in
// the background): a detection hot path must not block on a SOAP probe. Blind
// common URLs are tried only when no ONVIF URI is cached. deadline caps every
// fetch so a dead camera cannot turn one snapshot into a 40s stall.
func grabSnapshotNative(app *App, camID string, dest string, deadline time.Time) bool {
	cam, _ := cameraByID(app, camID)
	if cam == nil {
		return false
	}
	var dev = onvifGetCached(cam)
	var uri string
	if dev != nil {
		uri = dev.snapshotURI()
	}
	var fetch = func(u string, max time.Duration) ([]byte, string, error) {
		var t = snapshotFetchTimeout(max, deadline)
		if t <= 0 {
			return nil, "", fmt.Errorf("snapshot native timeout")
		}
		return fetchSnapshotWithAuth(u, cam.Onvif.Username, cam.Onvif.Password, t)
	}
	// 1) Cached ONVIF snapshot URI (warmed at startup).
	if uri != "" {
		if data, ctype, err := fetch(uri, 1500*time.Millisecond); err == nil && len(data) > 2 && isJPEG(data, ctype) {
			if err := os.WriteFile(dest, data, 0o640); err == nil {
				return true
			}
		} else {
			logIt(LDEBUG, "snapshot native uri failed", map[string]string{"camera": camID, "uri": uri, "error": fmt.Sprintf("%v", err)})
		}
		return false
	}

	// 2) No cached URI: try common direct URLs derived from the camera IP.
	// Each probe is short and the whole loop stops at the deadline.
	var ip = cameraHost(cam)
	for _, cand := range snapshotCandidates(ip) {
		if data, ctype, err := fetch(cand, 700*time.Millisecond); err == nil && len(data) > 2 && isJPEG(data, ctype) {
			if err := os.WriteFile(dest, data, 0o640); err == nil {
				if dev != nil {
					dev.setSnapshotURI(cand)
				}
				logIt(LDEBUG, "snapshot fallback url succeeded", map[string]string{"camera": camID, "url": cand})
				return true
			}
		}
	}
	return false
}

// decodeH264AUToImage decodes a single complete H264 access unit
// (SPS/PPS+IDR) via Eyevinn hi264 to an in-memory 4:2:0 image.
func decodeH264AUToImage(au [][]byte, camID string) (*image.YCbCr, bool) {
	if len(au) == 0 {
		return nil, false
	}
	annexb, err := h264.AnnexB(au).Marshal()
	if err != nil {
		return nil, false
	}
	hidDec := decoder.New()
	frame, err := hidDec.DecodeAnnexB(annexb)
	if err != nil || frame == nil {
		logIt(LDEBUG, "snapshot hi264 decode failed", map[string]string{"camera": camID, "error": fmt.Sprintf("%v", err)})
		return nil, false
	}
	// The hi264 decoder outputs 4:2:0 only. Guard the plane geometry before
	// tagging it 420: a non-420 stream must fail loudly, not encode with
	// swapped chroma (false colors).
	var w2 = (frame.Width + 1) / 2
	var h2 = (frame.Height + 1) / 2
	if frame.StrideC < w2 || len(frame.Cb) < frame.StrideC*(h2-1)+w2 || len(frame.Cr) < frame.StrideC*(h2-1)+w2 || len(frame.Y) < frame.StrideY*(frame.Height-1)+frame.Width {
		logIt(LDEBUG, "snapshot chroma geometry not 4:2:0, skipping", map[string]string{"camera": camID, "w": strconv.Itoa(frame.Width), "h": strconv.Itoa(frame.Height)})
		return nil, false
	}
	return &image.YCbCr{
		Y:              frame.Y,
		Cb:             frame.Cb,
		Cr:             frame.Cr,
		YStride:        frame.StrideY,
		CStride:        frame.StrideC,
		Rect:           image.Rect(0, 0, frame.Width, frame.Height),
		SubsampleRatio: image.YCbCrSubsampleRatio420,
	}, true
}

// decodeH264AUToJpeg decodes a single complete H264 access unit (SPS/PPS+IDR)
// via Eyevinn hi264 to a JPEG file. Shared by the live-RTSP and buffer paths.
func decodeH264AUToJpeg(au [][]byte, camID, dest string) bool {
	ycbcr, ok := decodeH264AUToImage(au, camID)
	if !ok {
		return false
	}
	var frame = struct{ Width, Height int }{ycbcr.Rect.Dx(), ycbcr.Rect.Dy()}
	f, err := os.Create(dest)
	if err != nil {
		return false
	}
	err = jpeg.Encode(f, ycbcr, &jpeg.Options{Quality: 85})
	f.Close()
	if err != nil {
		_ = os.Remove(dest)
		logIt(LDEBUG, "snapshot jpeg encode failed", map[string]string{"camera": camID, "error": err.Error()})
		return false
	}
	if s, e := os.Stat(dest); e != nil || s.Size() == 0 {
		_ = os.Remove(dest)
		return false
	}
	logIt(LDEBUG, "snapshot hi264 ok", map[string]string{"camera": camID, "path": dest, "w": strconv.Itoa(frame.Width), "h": strconv.Itoa(frame.Height)})
	return true
}

// grabSnapshotFromBuffer extracts the latest decodable IDR from the rolling
// MPEG-TS ring buffer (local tmpfs, no camera RTT) and decodes it to JPEG.
// Zero network delay and temporally aligned to the pre-event window.
// Returns false when buffer mode is off, buffer is empty, or decode fails
// so the caller falls through to the live chain.
func grabSnapshotFromBuffer(app *App, camID string, dest string) (bool, time.Time) {
	if app.cfg.Record.Mode != "buffer" {
		return false, time.Time{}
	}
	b := cameraBuffer(camID)
	// Pin the ring so the watcher does not prune segments while we read.
	b.pin()
	b.mu.Lock()
	segs := make([]BuffSeg, len(b.segs))
	copy(segs, b.segs)
	b.mu.Unlock()
	defer b.unpin()
	if len(segs) == 0 {
		return false, time.Time{}
	}
	// Newest first, try at most the last 3 complete segments.
	start := 0
	if len(segs) > 3 {
		start = len(segs) - 3
	}
	for i := len(segs) - 1; i >= start; i-- {
		// Stat before reading: the writer may append while we scan. Using the
		// pre-read mtime keeps the computed image time conservative (never
		// newer than the frame we decode).
		var end = segmentEndTime(segs[i].path)
		if ok, idrAge := decodeLatestIDRFromTs(segs[i].path, camID, dest); ok {
			// The IDR's wall-clock time is the segment's last write minus its
			// age inside the segment. Without the segment mtime the frame looks
			// newer than it is (the watcher/rotation lag is lost).
			var imageAt = end.Add(-idrAge)
			logIt(LDEBUG, "snapshot captured", map[string]string{
				"camera": camID, "snapshot": "buffer", "path": dest, "source": "buffer",
				"segment":      segs[i].path,
				"idr_age_ms":   strconv.FormatInt(idrAge.Milliseconds(), 10),
				"image_age_ms": strconv.FormatInt(time.Since(imageAt).Milliseconds(), 10),
			})
			return true, imageAt
		}
	}
	return false, time.Time{}
}

// decodeLatestIDRFromTs demuxes one MPEG-TS segment, keeps the last random-access
// AU (with its SPS/PPS) and decodes it to JPEG. Tolerates partially-written
// (still-recording) segments by decoding whatever IDRs are complete so far.
// TODO: avoid the per-AU deep copy (keep NALU offsets into a shared arena and
// decode once); the copy is bounded (one AU) so it stays as-is for now.
func decodeLatestIDRFromTs(path, camID, dest string) (bool, time.Duration) {
	f, err := os.Open(path)
	if err != nil {
		return false, 0
	}
	defer f.Close()
	r := &mpegts.Reader{R: f}
	if err := r.Initialize(); err != nil {
		return false, 0
	}
	var h264Track *mpegts.Track
	for _, t := range r.Tracks() {
		if _, ok := t.Codec.(*tscodecs.H264); ok {
			h264Track = t
			break
		}
	}
	if h264Track == nil {
		return false, 0
	}
	var sps, pps []byte
	var lastAU [][]byte
	var lastSPS, lastPPS []byte
	// PTS is in 90kHz units. Track the last IDR and the newest AU so the
	// caller can tell how stale the decoded frame is (the buffer keeps the
	// last IDR of the segment, which can precede the event by one GOP).
	var idrPTS int64 = -1
	var maxPTS int64 = -1
	r.OnDataH264(h264Track, func(pts int64, dts int64, au [][]byte) error {
		if pts > maxPTS {
			maxPTS = pts
		}
		for _, nalu := range au {
			if len(nalu) == 0 {
				continue
			}
			switch h264.NALUType(nalu[0] & 0x1F) {
			case h264.NALUTypeSPS:
				sps = append([]byte(nil), nalu...)
			case h264.NALUTypePPS:
				pps = append([]byte(nil), nalu...)
			}
		}
		if !h264.IsRandomAccess(au) {
			return nil
		}
		idrPTS = pts
		cp := make([][]byte, 0, len(au))
		for _, nalu := range au {
			cp = append(cp, append([]byte(nil), nalu...))
		}
		lastAU = cp
		if sps != nil {
			lastSPS = append([]byte(nil), sps...)
		}
		if pps != nil {
			lastPPS = append([]byte(nil), pps...)
		}
		return nil
	})
	for {
		if err := r.Read(); err != nil {
			break // EOF or short read on in-progress segment: decode what we have
		}
	}
	if len(lastAU) == 0 {
		return false, 0
	}
	var age time.Duration
	if idrPTS >= 0 && maxPTS > idrPTS {
		age = time.Duration(maxPTS-idrPTS) * time.Second / 90000
	}
	hasSPS, hasPPS := false, false
	for _, nalu := range lastAU {
		if len(nalu) == 0 {
			continue
		}
		switch h264.NALUType(nalu[0] & 0x1F) {
		case h264.NALUTypeSPS:
			hasSPS = true
		case h264.NALUTypePPS:
			hasPPS = true
		}
	}
	var complete [][]byte
	if !hasSPS && lastSPS != nil {
		complete = append(complete, lastSPS)
	}
	if !hasPPS && lastPPS != nil {
		complete = append(complete, lastPPS)
	}
	complete = append(complete, lastAU...)
	return decodeH264AUToJpeg(complete, camID, dest), age
}

// grabSnapshotViaGortsplibHi264 is the pure-Go fallback when ffmpeg is not available.
// It decodes the first IDR via Eyevinn hi264 (IDR-only, no B-frames) – it works for
// hi264-generated streams but often fails on real Tapo Main/High profile (B-frames/CABAC),
// hence ffmpeg is tried first when available.
func grabSnapshotViaGortsplibHi264(rtspURL, camID, dest string, timeout time.Duration) bool {
	u, err := base.ParseURL(rtspURL)
	if err != nil {
		return false
	}
	if timeout <= 0 || timeout > 7*time.Second {
		timeout = 7 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	c := newRTSPClient(u, "")
	// Single ctx timeout: closing the client unblocks Wait/reads when the
	// deadline fires (no second competing timer).
	go func() {
		<-ctx.Done()
		c.Close()
	}()
	if serr := rtspOpTimeout(timeout, func() error { return c.Start() }); serr != nil {
		logIt(LDEBUG, "snapshot rtsp start failed", map[string]string{"camera": camID, "error": serr.Error()})
		return false
	}
	defer c.Close()
	var desc *description.Session
	if derr := rtspOpTimeout(timeout, func() error {
		d, _, e := c.Describe(u)
		if e == nil {
			desc = d
		}
		return e
	}); derr != nil {
		logIt(LDEBUG, "snapshot rtsp describe failed", map[string]string{"camera": camID, "error": derr.Error()})
		return false
	}
	var forma *format.H264
	medi := desc.FindFormat(&forma)
	if medi == nil {
		logIt(LDEBUG, "snapshot no H264", map[string]string{"camera": camID})
		return false
	}
	rtpDec, err := forma.CreateDecoder()
	if err != nil {
		logIt(LDEBUG, "snapshot decoder failed", map[string]string{"camera": camID, "error": err.Error()})
		return false
	}
	hidDec := decoder.New()
	if serr := rtspOpTimeout(timeout, func() error {
		_, e := c.Setup(desc.BaseURL, medi, 0, 0)
		return e
	}); serr != nil {
		logIt(LDEBUG, "snapshot setup failed", map[string]string{"camera": camID, "error": serr.Error()})
		return false
	}
	done := make(chan struct{})
	var once sync.Once
	var success bool
	var successMu sync.Mutex
	c.OnPacketRTP(medi, forma, func(pkt *rtp.Packet) {
		select {
		case <-ctx.Done():
			return
		default:
		}
		au, _, err := rtpDec.Decode2(pkt)
		if err != nil {
			return
		}
		if !h264.IsRandomAccess(au) {
			return
		}
		hasSPS, hasPPS := false, false
		for _, nalu := range au {
			if len(nalu) == 0 {
				continue
			}
			t := h264.NALUType(nalu[0] & 0x1F)
			if t == h264.NALUTypeSPS {
				hasSPS = true
			}
			if t == h264.NALUTypePPS {
				hasPPS = true
			}
		}
		var complete [][]byte
		if !hasSPS && forma.SPS != nil {
			complete = append(complete, forma.SPS)
		}
		if !hasPPS && forma.PPS != nil {
			complete = append(complete, forma.PPS)
		}
		complete = append(complete, au...)
		annexb, err := h264.AnnexB(complete).Marshal()
		if err != nil {
			return
		}
		frame, err := hidDec.DecodeAnnexB(annexb)
		if err != nil || frame == nil {
			logIt(LDEBUG, "snapshot hi264 decode failed", map[string]string{"camera": camID, "error": fmt.Sprintf("%v", err)})
			return
		}
		// Guard the plane geometry like decodeH264AUToJpeg: a non-420
		// stream must fail loudly, not encode with swapped chroma.
		var w2 = (frame.Width + 1) / 2
		var h2 = (frame.Height + 1) / 2
		if frame.StrideC < w2 || len(frame.Cb) < frame.StrideC*(h2-1)+w2 || len(frame.Cr) < frame.StrideC*(h2-1)+w2 || len(frame.Y) < frame.StrideY*(frame.Height-1)+frame.Width {
			logIt(LDEBUG, "snapshot chroma geometry not 4:2:0, skipping", map[string]string{"camera": camID, "w": strconv.Itoa(frame.Width), "h": strconv.Itoa(frame.Height)})
			return
		}
		rect := image.Rect(0, 0, frame.Width, frame.Height)
		ycbcr := &image.YCbCr{
			Y:              frame.Y,
			Cb:             frame.Cb,
			Cr:             frame.Cr,
			YStride:        frame.StrideY,
			CStride:        frame.StrideC,
			Rect:           rect,
			SubsampleRatio: image.YCbCrSubsampleRatio420,
		}
		f, err := os.Create(dest)
		if err != nil {
			return
		}
		err = jpeg.Encode(f, ycbcr, &jpeg.Options{Quality: 85})
		f.Close()
		if err != nil {
			_ = os.Remove(dest)
			logIt(LDEBUG, "snapshot jpeg encode failed", map[string]string{"camera": camID, "error": err.Error()})
			return
		}
		if s, e := os.Stat(dest); e != nil || s.Size() == 0 {
			_ = os.Remove(dest)
			return
		}
		successMu.Lock()
		success = true
		successMu.Unlock()
		logIt(LDEBUG, "snapshot rtsp hi264 ok", map[string]string{"camera": camID, "path": dest, "w": strconv.Itoa(frame.Width), "h": strconv.Itoa(frame.Height)})
		once.Do(func() { close(done) })
	})
	if perr := rtspOpTimeout(timeout, func() error {
		_, e := c.Play(nil)
		return e
	}); perr != nil {
		logIt(LDEBUG, "snapshot play failed", map[string]string{"camera": camID, "error": perr.Error()})
		return false
	}
	select {
	case <-done:
		successMu.Lock()
		ok := success
		successMu.Unlock()
		return ok
	case <-ctx.Done():
		logIt(LDEBUG, "snapshot rtsp timeout", map[string]string{"camera": camID})
		return false
	}
}

// grabSnapshotFast takes a JPEG snapshot via direct RTSP (gortsplib) + pure-Go
// H.264 IDR decode (Eyevinn hi264). No ffmpeg, no go2rtc frame API. Returns true on success.
// It connects to the camera's RTSP URL, waits for the next IDR, decodes it to YUV and
// encodes to JPEG. timeout bounds the whole RTSP exchange.
func grabSnapshotFast(app *App, camID string, dest string, timeout time.Duration) bool {
	cam, _ := cameraByID(app, camID)
	if cam == nil {
		return false
	}
	// When go2rtc runs, use the relay rtsp://127.0.0.1:8554/camN (a single connection to the camera), else direct.
	var rtspURL = recordingsSource(app, cam, camID)
	if rtspURL == "" {
		rtspURL = cam.RtspURL
	}
	if rtspURL == "" {
		return false
	}
	// pure-Go RTSP snapshot (hi264 IDR-only) via go2rtc relay — ONVIF HTTP stays primary
	if ok := grabSnapshotViaGortsplibHi264(rtspURL, camID, dest, timeout); ok {
		return true
	}
	logIt(LDEBUG, "snapshot rtsp hi264 failed (IDR-only, B-frames unsupported)", map[string]string{"camera": camID, "src": redactRTSPUserInfo(rtspURL)})
	return false
}

// grabSnapshotHttp tries common HTTP snapshot URLs for Tapo cameras (fallback when go2rtc fails).
// Each probe is bounded by the remaining chain deadline.
func grabSnapshotHttp(app *App, camID string, dest string, deadline time.Time) bool {
	cam, _ := cameraByID(app, camID)
	if cam == nil {
		return false
	}
	var ip = cameraHost(cam)
	if ip == "" {
		return false
	}
	for _, cand := range snapshotCandidates(ip) {
		var t = snapshotFetchTimeout(1500*time.Millisecond, deadline)
		if t <= 0 {
			return false
		}
		if data, ctype, err := fetchSnapshotWithAuth(cand, cam.Onvif.Username, cam.Onvif.Password, t); err == nil && len(data) > 2 && isJPEG(data, ctype) {
			if err := os.WriteFile(dest, data, 0o640); err == nil {
				logIt(LDEBUG, "snapshot http fallback ok", map[string]string{"camera": camID, "url": cand})
				return true
			}
		}
	}
	return false
}

// snapCamStat tracks per-camera snapshot provenance for /api/system/status:
// where snapshots come from and the last failure cause. A camera silently
// serving "NO SIGNAL" placeholders is otherwise invisible to the user.
type snapCamStat struct {
	counts map[string]int64
	last   string
	lastOK bool
	lastAt int64
	err    string
}

var snapStatMtx sync.Mutex
var snapStat = map[string]*snapCamStat{}

// snapRecord notes one snapshot attempt outcome for a camera.
func snapRecord(camID, source string, ok bool, errMsg string) {
	snapStatMtx.Lock()
	defer snapStatMtx.Unlock()
	var st = snapStat[camID]
	if st == nil {
		st = &snapCamStat{counts: map[string]int64{}}
		snapStat[camID] = st
	}
	if source == "" {
		source = "failed"
	}
	st.counts[source]++
	st.last = source
	st.lastOK = ok
	st.lastAt = time.Now().Unix()
	if ok {
		st.err = ""
	} else if errMsg != "" {
		st.err = errMsg
	}
}

// Snapshot freshness bounds. The rolling buffer keeps the last IDR of the
// current segment, which can precede the event by one GOP. That is still the
// best image we can get at the event time: waiting for a "fresh" live source
// used to cost tens of seconds (blind HTTP probes + a failing RTSP grab) and
// the resulting frame was taken long after the event anyway. The 1.5s bound is
// therefore only used to decide whether a best-mode alert should try one short
// native grab; the buffer frame itself is accepted immediately.
const (
	snapshotMaxIDRAge          = 1500 * time.Millisecond
	snapshotMaxBoxPairAge      = 1500 * time.Millisecond
	snapshotBoxMaxAge          = 1500 * time.Millisecond
	snapshotBufferMaxUsableAge = 10 * time.Second
	// snapshotChainBudget caps every live fallback when the ring has no
	// decodable frame (cold start, recorder down, legacy event mode).
	snapshotChainBudget = 4 * time.Second
	// snapshotBestNativeBudget is the only live attempt a best-mode alert
	// makes over a usable buffer frame: enough for a healthy native JPEG,
	// short enough that the detection is not delayed.
	snapshotBestNativeBudget = 1500 * time.Millisecond
	// snapshotNativeBudget/snapshotRTSPBudget split the fallback chain so a
	// blind native probe cannot starve the RTSP source.
	snapshotNativeBudget = 1500 * time.Millisecond
	snapshotRTSPBudget   = 2 * time.Second
)

// snapGrab describes one snapshot capture: where it came from, when the image
// was actually taken, and how old it is (0 for live sources).
type snapGrab struct {
	source  string
	ok      bool
	imageAt time.Time
	age     time.Duration
}

// Snapshot source seams: production points at the real grabbers; tests swap
// them to exercise ordering and deadlines without a camera. They are only
// mutated by tests (which do not run in parallel).
var (
	snapshotGrabBuffer = grabSnapshotFromBuffer
	snapshotGrabNative = grabSnapshotNative
	snapshotGrabRTSP   = grabSnapshotFast
	snapshotGrabHTTP   = grabSnapshotHttp
)

// snapshotFetchTimeout returns max capped by the time left before deadline.
// 0 means the deadline has passed and the caller must skip the request.
func snapshotFetchTimeout(max time.Duration, deadline time.Time) time.Duration {
	var remaining = time.Until(deadline)
	if remaining <= 0 {
		return 0
	}
	if max > 0 && remaining > max {
		return max
	}
	return remaining
}

// earlierDeadline returns the earlier of a and b.
func earlierDeadline(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}
	return a
}

// grabSnapshotChain tries every snapshot source in order and records the
// outcome for status. Buffer-first: a decodable ring frame is used at once;
// live sources are only attempted when the ring has no frame at all.
// preferFresh lets a Pushover "best" alert spend one short native grab when the
// buffer IDR is older than snapshotMaxIDRAge (the frame may be one GOP behind
// the SEI boxes). Returns the winning source name ("" when all failed).
func grabSnapshotChain(app *App, camID, dest string) (string, bool) {
	var g = grabSnapshotChainMeta(app, camID, dest, false)
	return g.source, g.ok
}

func grabSnapshotChainMeta(app *App, camID, dest string, preferFresh bool) snapGrab {
	return grabSnapshotChainMetaBudget(app, camID, dest, preferFresh, snapshotChainBudget)
}

// grabSnapshotChainMetaBudget is grabSnapshotChainMeta with an explicit live
// fallback budget (tests use a short one).
func grabSnapshotChainMetaBudget(app *App, camID, dest string, preferFresh bool, budget time.Duration) snapGrab {
	if budget <= 0 {
		budget = snapshotChainBudget
	}
	var deadline = time.Now().Add(budget)

	if ok, imageAt := snapshotGrabBuffer(app, camID, dest); ok {
		var g = snapGrab{source: "buffer", ok: true, imageAt: imageAt, age: time.Since(imageAt)}
		if g.age > snapshotBufferMaxUsableAge {
			// The ring itself stopped advancing (camera offline/recorder
			// stuck): a live retry would only add timeouts. Keep the frame.
			snapRecord(camID, "buffer", true, "very stale IDR")
			logIt(LWARN, "snapshot buffer very stale, using it", map[string]string{
				"camera": camID, "image_age_ms": strconv.FormatInt(g.age.Milliseconds(), 10),
			})
			return g
		}
		if preferFresh && g.age > snapshotMaxIDRAge {
			// Best mode only: try one short native grab so the attached frame
			// is aligned with the live SEI boxes. The buffer JPEG is already
			// on disk, so a miss costs at most snapshotBestNativeBudget.
			var nativeDeadline = earlierDeadline(deadline, time.Now().Add(snapshotBestNativeBudget))
			if snapshotGrabNative(app, camID, dest, nativeDeadline) {
				snapRecord(camID, "native", true, "")
				return snapGrab{source: "native", ok: true, imageAt: time.Now()}
			}
			logIt(LDEBUG, "snapshot best-mode native miss, using buffer", map[string]string{
				"camera": camID, "image_age_ms": strconv.FormatInt(g.age.Milliseconds(), 10),
			})
		}
		snapRecord(camID, "buffer", true, "")
		logIt(LDEBUG, "snapshot buffer used", map[string]string{
			"camera": camID, "image_age_ms": strconv.FormatInt(g.age.Milliseconds(), 10),
		})
		return g
	}

	// No decodable ring frame: bounded live fallback. Each source gets a
	// slice of the remaining budget; the total never exceeds it.
	if time.Now().Before(deadline) {
		var nativeDeadline = earlierDeadline(deadline, time.Now().Add(snapshotNativeBudget))
		if snapshotGrabNative(app, camID, dest, nativeDeadline) {
			snapRecord(camID, "native", true, "")
			return snapGrab{source: "native", ok: true, imageAt: time.Now()}
		}
	}
	if time.Now().Before(deadline) {
		var t = snapshotFetchTimeout(snapshotRTSPBudget, deadline)
		if t > 0 && snapshotGrabRTSP(app, camID, dest, t) {
			snapRecord(camID, "rtsp/gortsplib", true, "")
			return snapGrab{source: "rtsp/gortsplib", ok: true, imageAt: time.Now()}
		}
	}
	if time.Now().Before(deadline) && snapshotGrabHTTP(app, camID, dest, deadline) {
		snapRecord(camID, "http-fallback", true, "")
		return snapGrab{source: "http-fallback", ok: true, imageAt: time.Now()}
	}
	snapRecord(camID, "failed", false, "all snapshot sources failed")
	return snapGrab{}
}

// snapshotWarmupStart resolves each camera's ONVIF snapshot URI in the
// background so a detection never pays the discovery/SOAP cost on its critical
// path. One goroutine per camera keeps a slow/offline device from delaying the
// others; cameras that were offline at boot are retried slowly.
func snapshotWarmupStart(app *App) {
	if app == nil || app.cfg == nil {
		return
	}
	for i := range app.cfg.Cameras {
		var cam = &app.cfg.Cameras[i]
		if !cam.Enabled || cam.Onvif.Url == "" {
			continue
		}
		// ONVIF-source cameras are discovered by their event loop already;
		// warming them here would only race that first discovery.
		if sourceHas(camDetectionSource(app.cfg, cam), "onvif") {
			continue
		}
		var camID = fmt.Sprintf("cam%d", i)
		go func(cam *CameraCfg, camID string) {
			time.Sleep(2 * time.Second)
			var logged bool
			for {
				var dev = onvifGet(cam)
				if dev != nil && dev.cachedErr() == nil && dev.snapshotURI() != "" {
					if !logged {
						logIt(LDEBUG, "snapshot uri cached", map[string]string{"camera": camID})
						logged = true
					}
				}
				time.Sleep(10 * time.Minute)
			}
		}(cam, camID)
	}
}

// ---------------- alerts: best snapshot set --------------------

// snapCandidate is one still that may be attached to a Pushover message.
// boxes are the SEI boxes seen at capture time (empty when none/unknown) and
// at is when the image itself was taken (for pairing/tie-breaks). source is
// the capture origin ("buffer", "native", ...) for diagnostics.
type snapCandidate struct {
	path        string
	boxes       []detBox
	at          time.Time
	source      string
	placeholder bool
	// index is the snapshot index used by /snapshot/{n} and vision_results:
	// 0 = primary, 1..N = burst extras.
	index int
	// vision fields are filled when YOLO analysis was used to score/select
	// this candidate (best mode) or when a stored result applies to it.
	visionLabel string
	visionConf  float64
	visionCount int
}

// detSnapSet collects the candidates for one detection while the timed burst
// runs. The notification goroutine waits for done (bounded) and then picks the
// best frame; late extras are simply absent from the snapshot.
type detSnapSet struct {
	mu    sync.Mutex
	cands []snapCandidate
	done  chan struct{}
	once  sync.Once
}

func newDetSnapSet() *detSnapSet {
	return &detSnapSet{done: make(chan struct{})}
}

func (s *detSnapSet) add(c snapCandidate) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.cands = append(s.cands, c)
	s.mu.Unlock()
}

func (s *detSnapSet) finish() {
	if s == nil {
		return
	}
	s.once.Do(func() { close(s.done) })
}

// wait blocks until the burst completes or max elapses. max <= 0 returns
// immediately (send whatever is already captured).
func (s *detSnapSet) wait(max time.Duration) {
	if s == nil || max <= 0 {
		return
	}
	select {
	case <-s.done:
	case <-time.After(max):
	}
}

func (s *detSnapSet) snapshot() []snapCandidate {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]snapCandidate(nil), s.cands...)
}

// detSnapSets maps a detection id to its in-flight candidate set so a late
// tag-promotion notification can reuse the same boxes. Entries expire after a
// few minutes (covers continuous bursts, capped at 180s); the push path holds
// its own pointer, so expiration only affects later lookups.
const detSnapSetTTL = 4 * time.Minute

var detSnapSetsMtx sync.Mutex
var detSnapSets = map[string]*detSnapSet{}

func registerDetSnapSet(id string) *detSnapSet {
	var s = newDetSnapSet()
	detSnapSetsMtx.Lock()
	detSnapSets[id] = s
	detSnapSetsMtx.Unlock()
	time.AfterFunc(detSnapSetTTL, func() { dropDetSnapSet(id, s) })
	return s
}

func detSnapSetByID(id string) *detSnapSet {
	detSnapSetsMtx.Lock()
	defer detSnapSetsMtx.Unlock()
	return detSnapSets[id]
}

func dropDetSnapSet(id string, s *detSnapSet) {
	detSnapSetsMtx.Lock()
	if detSnapSets[id] == s {
		delete(detSnapSets, id)
	}
	detSnapSetsMtx.Unlock()
}

// detectionSnapshotCandidates returns the stored candidates of a detection
// (primary + extras) without boxes. Used when the in-memory set is gone (tag
// promotion after expiry/restart): scoring then falls back to sharpness.
func detectionSnapshotCandidates(d *Detection) []snapCandidate {
	if d == nil {
		return nil
	}
	var out []snapCandidate
	if d.snapshotPath != "" {
		// The in-memory set is gone (late tag promotion/restart): the stored
		// trigger-frame boxes are the only SEI data left for the primary.
		out = append(out, snapCandidate{path: d.snapshotPath, boxes: parseBoxesJSON(d.bboxJSON), index: 0})
	}
	for _, p := range strings.Split(d.extraSnap, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, snapCandidate{path: p, index: len(out)})
		}
	}
	return out
}

func absDuration(d time.Duration) time.Duration {
	if d < 0 {
		return -d
	}
	return d
}

// snapStatusJSON renders a camera's snapshot provenance for the status payload.
func snapStatusJSON(camID string) string {
	snapStatMtx.Lock()
	st := snapStat[camID]
	// Copy the fields while still holding the lock: st is mutated under
	// snapStatMtx by snapRecord, so reading st.last/st.err after Unlock raced
	// the writers (torn string headers).
	var last, lastErr string
	if st != nil {
		last, lastErr = st.last, st.err
	}
	snapStatMtx.Unlock()
	if st == nil {
		return kv("snapshot_source", "none") + "," + kv("snapshot_last_error", "")
	}
	return kv("snapshot_source", last) + "," + kv("snapshot_last_error", lastErr)
}

// collectDetection writes snapshot+clip for a detection and records it.
// src is the RTSP URL, or "" to write test placeholder media.
func collectDetection(app *App, camID string, camName string, src string, dtype string) (*Detection, error) {
	return collectDetectionWithID(app, camID, camName, src, dtype, newID(), "test", "")
}

// collectDetectionWithID is collectDetection with a caller-provided id. The
// grouping layer reserves the id (and its active-rec slot) BEFORE the slow
// snapshot capture so concurrent events extend this group instead of forking
// a second one. srcKind records the detection source (onvif, rtsp, test).
// bbox is the triggering frame's RTSP SEI boxes (JSON, "" for ONVIF events).
func collectDetectionWithID(app *App, camID string, camName string, src string, dtype string, id string, srcKind string, bbox string) (*Detection, error) {
	var base = app.cfg.Server.DataDir + "/detections/" + time.Now().Local().Format("2006-01-02") + "/" + camID
	if err := ensureDir(base); err != nil {
		return nil, err
	}
	var now = time.Now().Unix()
	var startedAt = time.Now()
	var snap = base + "/" + friendlyTS(now) + "-" + id + "-snap.jpg"
	var clip = base + "/" + friendlyTS(now) + "-" + id + "-" + dtype + ".mp4"
	// Separate switches so recording (clips) and snapshots can be enabled on their own.
	var snapOn = snapshotsEnabled()
	var recordOn = recordingEnabled()
	// Pin the rolling buffer as soon as the event is accepted, before the
	// snapshot chain runs. A buffer IDR older than 1.5 s falls back to native
	// ONVIF/RTSP snapshots and can take many seconds; without this early pin
	// the watcher prunes the event window (pre_detection is short) before
	// assembleClip is even started, and the detection ends up with no clip.
	var clipBuf *CameraBuffer
	var clipPinned bool
	if src != "" && recordOn && app.cfg.Record.Mode == "buffer" {
		clipBuf = cameraBuffer(camID)
		clipBuf.pin()
		clipPinned = true
		defer func() {
			if clipPinned {
				clipBuf.unpin()
			}
		}()
	}
	var count = app.cfg.Record.Snapshots.Count
	// count < 0 means continuous: keep shooting at interval_s while the
	// camera reports the detection as active (bounded, see burst caps).
	// count == 0 is treated as 1 (use snapshots.enabled=false for none).
	var continuous = count < 0
	if count == 0 {
		count = 1
	}
	var interval = app.cfg.Record.Snapshots.IntervalS
	if interval < 1 {
		interval = 1
	}
	var extraCount = count - 1
	if continuous {
		extraCount = -1 // sentinel understood by captureSnapshotBurst
	}
	// Best-frame selection needs the timed burst to finish before the alert is
	// sent. The set is registered before the burst goroutine so the notifier
	// can wait on it; in "primary" mode it stays nil (legacy behavior).
	var bestMode = snapOn && pushoverEnabled() && app.cfg.Alerts.Pushover.SendSnapshot && pushoverPickBest(app.cfg.Alerts.Pushover)
	var snapSet *detSnapSet
	var primaryPlaceholder bool
	// Vision LLM: register the detection before any async producer starts, so
	// the analysis runs once the row, the timed snapshot burst and the clip it
	// needs are all on disk (each producer reports below, success or not).
	if src != "" && llmAutoActive(app) && !detGateMuted(id, rearmLLM) {
		var ls = app.cfg.LLM.Source
		var needSnaps = snapOn && (extraCount > 0 || continuous) && llmUsesSnapshots(ls)
		var needClip = recordOn && (llmUsesVideo(ls) || !snapOn)
		llmTrack(app, id, needSnaps, needClip)
	}

	if src == "" {
		// Test placeholder media (no-op rows for manual testing). The text
		// probe uses a .txt sidecar (never .mp4) so detectionClipURL never
		// advertises plain text as video/mp4; clipPath stays empty.
		_ = writePlaceholderJpg(snap)
		var probe = []byte("taponvr test clip placeholder")
		var txtClip = strings.TrimSuffix(clip, ".mp4") + ".txt"
		_ = os.WriteFile(txtClip, probe, 0o640)
	} else {
		var primaryCandidate snapCandidate
		var primaryValid bool
		if snapOn {
			// Capture the primary snapshot: rolling-buffer IDR first (zero delay,
			// pre-event aligned), then native ONVIF, pure-Go RTSP, http fallback,
			// then placeholder. No ffmpeg/go2rtc.
			var grab = grabSnapshotChainMeta(app, camID, snap, bestMode)
			var source, ok = grab.source, grab.ok
			if !ok {
				source = "failed"
			}
			if ok {
				if s, e := os.Stat(snap); e != nil || s.Size() == 0 {
					ok = false
				}
			}
			if !ok {
				_ = os.Remove(snap)
				_ = writePlaceholderJpg(snap)
				if s, e := os.Stat(snap); e == nil && s.Size() > 0 {
					source = "placeholder"
					ok = true
					snapRecord(camID, "placeholder", true, "live sources failed; placeholder served")
					logIt(LWARN, "snapshot fallback to placeholder", map[string]string{"camera": camID, "snapshot": "primary", "path": snap})
				}
			}
			if ok {
				logIt(LDEBUG, "snapshot captured", map[string]string{
					"camera": camID, "snapshot": "primary", "path": snap, "source": source,
				})
				primaryPlaceholder = source == "placeholder"
				// The trigger-frame boxes only describe this image when the
				// frame is fresh and close to the trigger: a buffer IDR can
				// precede the SEI event by one GOP, and a slow grab moves the
				// image away from the boxes. Never pair them in those cases.
				primaryCandidate = snapCandidate{
					path:        snap,
					at:          grab.imageAt,
					source:      source,
					placeholder: source == "placeholder",
				}
				if primaryCandidate.at.IsZero() {
					primaryCandidate.at = time.Now()
				}
				if source != "placeholder" {
					var boxes []detBox
					if source == "buffer" {
						// The ring frame is one GOP behind the live stream: use
						// the SEI history at the image timestamp instead of the
						// current boxes, and fall back to the trigger boxes only
						// when the image is close enough to the trigger instant.
						if b, _, ok := seiBoxesAt(camID, primaryCandidate.at, snapshotMaxBoxPairAge); ok {
							boxes = b
						}
						if len(boxes) == 0 && absDuration(primaryCandidate.at.Sub(startedAt)) <= snapshotMaxBoxPairAge {
							boxes = parseBoxesJSON(bbox)
						}
					} else if absDuration(primaryCandidate.at.Sub(startedAt)) <= snapshotMaxBoxPairAge {
						boxes = parseBoxesJSON(bbox)
						// ONVIF-triggered events carry no boxes even when the
						// RTSP reader is also active (source "both"): borrow
						// the live ones when they line up with the frame.
						if len(boxes) == 0 {
							if b, at, ok := latestSEIBoxes(camID, snapshotBoxMaxAge); ok && absDuration(primaryCandidate.at.Sub(at)) <= snapshotMaxBoxPairAge {
								boxes = b
							}
						}
					}
					primaryCandidate.boxes = boxes
				}
				logIt(LDEBUG, "snapshot boxes paired", map[string]string{
					"camera": camID, "snapshot": "primary", "source": source,
					"boxes":        strconv.Itoa(len(primaryCandidate.boxes)),
					"image_age_ms": strconv.FormatInt(time.Since(primaryCandidate.at).Milliseconds(), 10),
				})
				primaryValid = true
			} else {
				logIt(LWARN, "snapshot failed", map[string]string{"camera": camID, "snapshot": "primary"})
				_ = os.Remove(snap)
			}
			if bestMode {
				snapSet = registerDetSnapSet(id)
				if primaryValid {
					snapSet.add(primaryCandidate)
				}
				if !(extraCount > 0 || continuous) {
					snapSet.finish()
				}
			}
			// The remaining snapshots are captured in the background, spaced at
			// least `interval` seconds apart. Kept async so it does not delay
			// the primary snapshot / detection.
			if extraCount > 0 || continuous {
				go func() {
					defer llmNoteReady(app, id, llmNeedSnaps)
					defer snapSet.finish() // nil-safe; wakes the notifier on every path
					// Extras are buffer-first even in best mode: the SEI history
					// pairs each frame with the boxes of its own timestamp and
					// YOLO scores the image, so a slow native retry per extra
					// would only push the burst past best_max_wait_s.
					var extra = captureSnapshotBurstMeta(app, base, id, camID, extraCount, interval, now, false, snapSet.add)
					if len(extra) == 0 {
						return
					}
					_ = dbAppendSnapPaths(app.db, id, extra)
					// Refresh the cached total size with the extra snapshots.
					if det, derr := getDetection(app.db, id); derr == nil && det != nil {
						_ = dbSetSize(app.db, id, detectionSize(det))
						// Upload the burst only (the clip is uploaded by its own
						// producer: re-sending hundreds of MB here was wasteful).
						// A failure resets the uploaded flag so the hourly retry
						// loop picks the row up; logging-only lost failed extras
						// forever.
						if s3UploadEnabled() {
							var jobs []s3PutJob
							for _, p := range extra {
								jobs = append(jobs, s3PutJob{key: s3KeyForPath(p), path: p, contentType: "image/jpeg"})
							}
							if len(jobs) > 0 && !s3PutFiles(app, jobs) {
								_ = dbResetUploaded(app.db, id)
								logIt(LWARN, "s3 upload pending after snapshot burst", map[string]string{"id": id})
							}
						}
					}
					// Vision on burst extras (only when vision.snapshots=all).
					queueVisionForExtras(app, id, extra)
				}()
			}
		}
	}
	// Merge extensions that landed while snapshots were being captured: the
	// reserved slot may already end later than this stale computation.
	var endedAt = now + int64(app.cfg.Record.PostDetection)
	if cur := getActiveRec(camID); cur != nil && cur.id == id && cur.endAt > endedAt {
		endedAt = cur.endAt
	}
	var d Detection
	d.id = id
	d.cameraID = camID
	d.camName = camName
	d.detType = normalizeDetType(dtype)
	d.detTypes = d.detType
	d.detSource = normalizeDetSource(srcKind)
	d.confidence = 0.9
	// Buffer mode starts the clip pre_detection seconds before the event (the
	// rolling buffer provides that footage). Event mode has no pre-roll: the
	// recording starts now, so a startedAt shifted back would lie.
	d.startedAt = now
	if app.cfg.Record.Mode == "buffer" {
		d.startedAt = now - int64(app.cfg.Record.PreDetection)
	}
	d.endedAt = endedAt
	d.bboxJSON = bbox
	// Event-mode clips are recorded asynchronously after the row is inserted
	// (recordEventClipAsync stores clip_path when the file is ready); buffer
	// mode is assembled asynchronously by assembleClip. Either way the row is
	// inserted without a clip path and the UI shows "assembling…".
	var clipPath string
	// Only advertise a snapshot when the file really exists (e.g. snapshots
	// disabled means no file was written) so clients don't get a 404 link.
	var snapPath string
	if s, e := os.Stat(snap); e == nil && s.Size() > 0 {
		snapPath = snap
	}
	d.snapshotPath = snapPath
	d.clipPath = clipPath
	// Stamp S3 expectation at insert so the pending counter and retry job only
	// track rows that were meant to be uploaded (not ones made while S3 was off).
	if s3UploadEnabled() && src != "" {
		d.s3Expected = 1
	}
	// Cache the media size (snapshot now; clip refreshed by assembleClip in
	// buffer mode, extras refreshed when the burst completes).
	d.sizeBytes = detectionSize(&d)
	// Insert while holding the grouping lock: a concurrent extension either
	// lands in the in-memory slot before this read (and is persisted here) or
	// waits until the row is established and merges via the DB path. This
	// closes the reserved-but-uninserted race for merged tags.
	groupMtx.Lock()
	if cur := getActiveRec(camID); cur != nil && cur.id == id {
		if cur.endAt > d.endedAt {
			d.endedAt = cur.endAt
		}
		if cur.detType != "" {
			d.detType = cur.detType
		}
		if cur.detTypes != "" {
			d.detTypes = cur.detTypes
		}
		if cur.detSource != "" {
			d.detSource = mergeDetSourceList(d.detSource, cur.detSource)
		}
	}
	if d.detTypes == "" {
		d.detTypes = d.detType
	}
	var derr = dbInsertDetection(app.db, &d)
	if derr == nil {
		// Row exists: mark the reserved slot established (keeps any end time
		// extensions that landed during the slow capture above).
		confirmActiveRec(camID, id, d.endedAt)
	}
	groupMtx.Unlock()
	if derr != nil {
		llmForget(id)
		return nil, derr
	}
	llmNoteReady(app, id, llmNeedRow)
	// S3 upload runs in the background: it can block for minutes on a hung
	// endpoint and must not stall the ONVIF webhook response or the grouping
	// path. Pushover is a separate goroutine so a slow upload never delays the
	// alert (and vice versa).
	go func(app *App, snap, id string, snapOn, recordOn bool, hasSrc bool) {
		if !s3UploadEnabled() || !hasSrc {
			return
		}
		// Upload each artifact independently: a failed/absent snapshot must
		// not suppress the clip upload (the clip is stored later by the async
		// recorder and uploaded from there).
		var allOK = true
		if snapOn {
			if snap == "" {
				allOK = false
			} else if e2 := s3PutFile(app, s3KeyForPath(snap), snap, "image/jpeg"); e2 != nil {
				logIt(LWARN, "s3 snapshot upload failed", map[string]string{"id": id, "error": e2.Error()})
				allOK = false
			}
		}
		// Both modes produce the clip asynchronously (assembleClip in buffer
		// mode, recordEventClipAsync in event mode): that path uploads it and
		// marks the row, so only a snapshot-only row is marked here.
		var clipPending = recordOn
		// Mark the row once every expected artifact is up. A failure
		// must reset the flag (assembleClip may already have marked it) or
		// the hourly retry loop would never retry the missing snapshot.
		if !allOK {
			_ = dbResetUploaded(app.db, id)
		} else if !clipPending {
			_ = dbSetUploaded(app.db, id)
		}
	}(app, snap, id, snapOn, recordOn, src != "")
	{
		var title = "Detection: " + camName
		var message = d.detType + " detected on " + camName
		go pushNotifyDetection(app, d.detType, title, message, &d, snapSet)
	}
	// Notify connected WebUI clients immediately ("motion detected").
	broadcastDetection(camID, camName, d.detType, bbox)
	mqttPublishDetection(&d)
	// Vision: async YOLO on the primary snapshot (never blocks clip/S3/push).
	// Degraded-silent when the API is down (vision_error only). A "NO SIGNAL"
	// placeholder is never sent: it cannot contain a detection and only wastes
	// a YOLO call.
	if snapPath != "" && !primaryPlaceholder {
		queueVisionForDetection(app, id, snapPath)
	}
	if clipBuf != nil {
		// Slot already reserved + confirmed above; re-confirm to fold in any
		// extension that landed during the S3/notify calls, then assemble.
		// The event pin taken before snapshot capture is transferred to the
		// assembly goroutine (it releases it when the clip is done or dropped).
		confirmActiveRec(camID, id, d.endedAt)
		clipAssembleAsync(app, clipBuf, id, clip, now, clipPinned)
		clipPinned = false
	}
	if recordOn && app.cfg.Record.Mode != "buffer" && src != "" {
		// Event mode: now that the row exists and the alert/UI/MQTT have been
		// notified, record the clip in the background and persist its path.
		recordEventClipAsync(app, src, clip, id)
	}
	return &d, nil
}

// recordEventClipAsync records one event-mode clip (no pre-roll buffer) in the
// background. The detection row already exists: markClipPending makes the UI
// show "assembling…" and the clip path is filled in once the file is durable.
func recordEventClipAsync(app *App, src string, out string, detID string) {
	if !clipJobStart() {
		logIt(LWARN, "event clip skipped (shutting down)", map[string]string{"id": detID})
		llmNoteReady(app, detID, llmNeedClip)
		return
	}
	markClipPending(detID)
	go func() {
		defer clipJobDone()
		defer unmarkClipPending(detID)
		defer llmNoteReady(app, detID, llmNeedClip)
		durSec := app.cfg.Record.PostDetection
		if err := recordClipGo(src, durSec, out); err != nil {
			logIt(LWARN, "event clip failed", map[string]string{"id": detID, "error": err.Error()})
			_ = os.Remove(out)
			return
		}
		if s, e := os.Stat(out); e != nil || s.Size() == 0 {
			logIt(LWARN, "event clip empty", map[string]string{"id": detID})
			_ = os.Remove(out)
			return
		}
		// The detection may have been deleted while recording: don't leave an
		// orphan file behind (reconciliation would only reclaim it much later).
		if cur, derr := getDetection(app.db, detID); derr != nil {
			logIt(LWARN, "event clip kept: detection lookup failed", map[string]string{"id": detID, "error": derr.Error()})
		} else if cur == nil {
			_ = os.Remove(out)
			logIt(LINFO, "event clip discarded (detection deleted during recording)", map[string]string{"id": detID})
			return
		}
		_ = dbSetClipPath(app.db, detID, out)
		det, derr := getDetection(app.db, detID)
		if derr != nil || det == nil {
			return
		}
		_ = dbSetSize(app.db, detID, detectionSize(det))
		mqttPublishDetection(det)
		if s3UploadEnabled() {
			if !s3RetryOne(app, det) {
				logIt(LWARN, "s3 upload pending after event clip", map[string]string{"id": detID})
			}
		}
	}()
}

// Bounds for continuous snapshot mode (count < 0): stop shooting when the
// camera reports inactive, but never exceed these even if it never does.
const maxContinuousSnaps = 60
const maxContinuousSecs = 180

// captureSnapshotBurst captures `count` trailing snapshots (numbered 1..count)
// for a detection. Snapshot i is scheduled at eventT + i*interval, and at
// least `interval` is enforced between two shots: when a grab (or the primary
// capture) overruns the schedule, the backlog shifts forward instead of
// firing back-to-back. With count < 0 (continuous mode) it keeps shooting
// until the camera reports the detection as inactive (bounded by the caps
// above). Each grab uses buffer IDR first, then native ONVIF, RTSP
// gortsplib+hi264, http fallback. No ffmpeg.
func captureSnapshotBurst(app *App, base string, detID string, camID string, count int, interval int, eventT int64) []string {
	return captureSnapshotBurstMeta(app, base, detID, camID, count, interval, eventT, false, nil)
}

// captureSnapshotBurstMeta is captureSnapshotBurst with an optional callback
// invoked for every successful shot. The callback receives the SEI boxes seen
// around the capture so the alert path can select the frame where the subject
// is largest. preferFresh tries the camera's native snapshot before the buffer
// (best-frame mode: the buffer IDR lags the SEI event). onSnap may be nil.
func captureSnapshotBurstMeta(app *App, base string, detID string, camID string, count int, interval int, eventT int64, preferFresh bool, onSnap func(snapCandidate)) []string {
	var paths []string
	// Clamp the schedule inputs: count<=16, interval<=30s and total burst
	// duration<=10min, so a misconfigured interval_s/count can neither pin
	// this goroutine in sleep nor loop far past any sane burst.
	if interval < 1 {
		interval = 1
	}
	if interval > 30 {
		logIt(LWARN, "snapshot burst interval clamped", map[string]string{"camera": camID, "id": detID, "interval": strconv.Itoa(interval)})
		interval = 30
	}
	var continuous = count < 0
	var max = count
	if continuous {
		max = maxContinuousSnaps
	} else if max > 16 {
		logIt(LWARN, "snapshot burst count clamped", map[string]string{"camera": camID, "id": detID, "count": strconv.Itoa(max)})
		max = 16
	}
	// Total duration cap: 10 minutes regardless of count*interval.
	if int64(max)*int64(interval) > 600 {
		max = 600 / interval
		if max < 1 {
			max = 1
		}
		logIt(LWARN, "snapshot burst duration clamped", map[string]string{"camera": camID, "id": detID, "max": strconv.Itoa(max)})
	}
	if max < 1 {
		return paths
	}
	var t0 = time.Unix(eventT, 0)
	// Burst starts right after the primary snapshot: enforce spacing from here
	// so a slow primary doesn't collapse the first extras onto each other.
	var lastFire = time.Now()
	for i := 1; i <= max; i++ {
		if continuous && !camIsActive(camID) {
			break // already inactive: don't even wait out the first interval
		}
		var scheduled = t0.Add(time.Duration(i*interval) * time.Second)
		var target = scheduled
		if minNext := lastFire.Add(time.Duration(interval) * time.Second); target.Before(minNext) {
			target = minNext
			if d := target.Sub(scheduled); d > 500*time.Millisecond {
				logIt(LDEBUG, "snapshot rescheduled", map[string]string{
					"camera": camID, "snapshot": strconv.Itoa(i),
					"shift_ms": strconv.FormatInt(d.Milliseconds(), 10),
				})
			}
		}
		// Poll at 50ms until the precise deadline (avoids second-truncation drift).
		// Cancellable: abort if the detection was deleted meanwhile.
		var polls int
		var deleted bool
		for time.Now().Before(target) {
			time.Sleep(50 * time.Millisecond)
			if polls++; polls%10 == 0 {
				if cur, derr := getDetection(app.db, detID); derr == nil && cur == nil {
					deleted = true
					break
				}
			}
		}
		if deleted {
			return paths
		}
		if continuous {
			if time.Since(t0).Seconds() > maxContinuousSecs {
				logIt(LWARN, "snapshot burst capped (duration)", map[string]string{"camera": camID, "id": detID})
				break
			}
			if !camIsActive(camID) {
				break // motion over
			}
		}
		// Stop if the detection was deleted meanwhile (e.g. "delete all"):
		// don't orphan snapshot files with no DB row behind them.
		if cur, derr := getDetection(app.db, detID); derr != nil || cur == nil {
			return paths
		}
		var p = base + "/" + friendlyTS(target.Unix()) + "-" + detID + "-snap" + strconv.Itoa(i) + ".jpg"
		var g = grabSnapshotChainMeta(app, camID, p, preferFresh)
		var source, ok = g.source, g.ok
		if !ok {
			source = "failed"
		}
		lastFire = time.Now() // spacing applies from shot completion, success or not
		if s, e := os.Stat(p); e == nil && s.Mode().IsRegular() && s.Size() > 0 && ok {
			paths = append(paths, p)
			if onSnap != nil {
				var boxes []detBox
				var boxAt time.Time
				// A buffer frame is the last IDR, which can be older than the
				// live SEI frame by one GOP: pair it with the SEI history at
				// the image timestamp, never with the current boxes. Live
				// sources are timestamped around the grab, so the latest boxes
				// are close enough (a short response delay at worst).
				if g.source == "buffer" {
					if b, at, ok := seiBoxesAt(camID, g.imageAt, snapshotMaxBoxPairAge); ok {
						boxes, boxAt = b, at
					}
				} else if b, at, ok := latestSEIBoxes(camID, snapshotBoxMaxAge); ok {
					boxes, boxAt = b, at
				}
				if !boxAt.IsZero() && absDuration(g.imageAt.Sub(boxAt)) > snapshotMaxBoxPairAge {
					boxes = nil // image and boxes are too far apart to trust
				}
				onSnap(snapCandidate{path: p, boxes: boxes, at: g.imageAt, source: g.source, index: i})
				logIt(LDEBUG, "snapshot boxes paired", map[string]string{
					"camera": camID, "snapshot": strconv.Itoa(i), "source": source,
					"boxes":        strconv.Itoa(len(boxes)),
					"image_age_ms": strconv.FormatInt(time.Since(g.imageAt).Milliseconds(), 10),
				})
			}
			logIt(LDEBUG, "snapshot captured", map[string]string{
				"camera": camID, "snapshot": strconv.Itoa(i), "path": p, "source": source,
			})
		} else {
			_ = os.Remove(p)
		}
	}
	if continuous && len(paths) >= maxContinuousSnaps {
		logIt(LWARN, "snapshot burst capped (count)", map[string]string{"camera": camID, "id": detID})
	}
	return paths
}

// dbAppendSnapPaths appends extra snapshot paths to a detection row, preserving
// any already recorded.
func dbAppendSnapPaths(store *DB, id string, paths []string) error {
	if len(paths) == 0 {
		return nil
	}
	// Single-statement append: a read-modify-write in Go loses paths when two
	// bursts for the same detection land concurrently (orphaned JPGs that are
	// never listed, never uploaded and never deleted).
	var add = strings.Join(paths, ",")
	_, e := store.db.Exec(
		"UPDATE detections SET extra_snapshots = CASE WHEN extra_snapshots IS NULL OR extra_snapshots='' THEN ? ELSE extra_snapshots || ',' || ? END WHERE id=?",
		add, add, id)
	return e
}

// ---------------- prune: retention ----------------------------

// pruneDeleteRow deletes one detection and its vision rows in a single
// transaction, logging failures instead of silently ignoring them. Returns
// false when the row could not be deleted: callers then keep its media, or the
// row would be left pointing at missing files.
func pruneDeleteRow(app *App, id string) bool {
	if err := dbDeleteDetectionRows(app.db, id); err != nil {
		logIt(LERR, "prune delete failed", map[string]string{"id": id, "error": err.Error()})
		return false
	}
	return true
}

// pruneMtx serializes retention passes: the boot pass, the daily loop and the
// hourly disk guard must never delete (and walk S3) concurrently.
var pruneMtx sync.Mutex

// pruneOnvifEvents deletes raw ONVIF events older than cutoff and returns the
// number removed.
func pruneOnvifEvents(app *App, cutoff int64) int64 {
	var res, err = app.db.db.Exec("DELETE FROM onvif_events WHERE created_at < ?", cutoff)
	if err != nil {
		logIt(LWARN, "onvif events prune failed", map[string]string{"error": err.Error()})
		return 0
	}
	if res == nil {
		return 0
	}
	n, _ := res.RowsAffected()
	return n
}

// Retention passes work in batches, so a huge backlog is never loaded in memory
// at once, and stop after pruneMaxDuration: S3 deletes are sequential with 60s
// timeouts each, and the disk guard and S3 retries wait for the pass to end.
// startPruneLoop resumes an unfinished pass after pruneResumeDelay. Vars so
// tests can shrink them.
var pruneBatch = 500
var pruneMaxDuration = 5 * time.Minute

const pruneResumeDelay = time.Minute

// pruneExpired deletes the rows returned by list (expired, unlocked, oldest
// first) batch by batch until none is left. more reports that it ran out of time.
func pruneExpired(app *App, deadline time.Time, list func(limit int) ([]Detection, error)) (removed int, more bool, err error) {
	for {
		batch, err := list(pruneBatch)
		if err != nil {
			return removed, false, err
		}
		var failed bool
		for i := range batch {
			if time.Now().After(deadline) {
				return removed, true, nil
			}
			// Delete the DB rows first (detection + vision in one transaction):
			// a crash then leaves orphan files (reclaimed next pass / visible
			// on disk) instead of DB rows pointing at missing media.
			if !pruneDeleteRow(app, batch[i].id) {
				failed = true
				continue
			}
			deleteDetectionFiles(app, &batch[i])
			removed++
		}
		// A row that cannot be deleted would be listed again forever: leave it
		// (and the rest) to the next daily pass.
		if failed || len(batch) < pruneBatch {
			return removed, false, nil
		}
	}
}

// pruneOnce runs one retention pass and reports whether it ran out of time
// with expired recordings left.
func pruneOnce(app *App) (more bool) {
	pruneMtx.Lock()
	defer pruneMtx.Unlock()
	var deadline = time.Now().Add(pruneMaxDuration)
	// Raw events have their own retention (default 30 days) so they cannot
	// grow forever when recordings are kept forever.
	var eventsCutoff int64
	if app.cfg.Server.EventsRetentionDays > 0 {
		eventsCutoff = time.Now().Add(-time.Duration(app.cfg.Server.EventsRetentionDays) * 24 * time.Hour).Unix()
	}
	// retention_days <= 0 means "keep forever": a zero cutoff would match every
	// row and wipe the archive (plus its S3 objects) at boot and daily.
	// The disk guard still runs below so "keep everything" cannot fill the
	// disk until writes fail.
	if app.cfg.Server.RetentionDays <= 0 {
		logIt(LINFO, "recordings prune skipped (retention_days <= 0 keeps everything)", nil)
		// Per-type windows ("keep this type for N days") are independent of the
		// global keep-forever switch and must still be honoured.
		more = pruneByType(app, deadline)
		var evRemoved int64
		if eventsCutoff > 0 {
			evRemoved = pruneOnvifEvents(app, eventsCutoff)
		}
		if evRemoved > 0 {
			logIt(LINFO, "onvif events pruned", map[string]string{"events_removed": strconv.FormatInt(evRemoved, 10), "events_retention_days": strconv.Itoa(app.cfg.Server.EventsRetentionDays)})
		}
		diskGuardPrune(app)
		if !more {
			reconcileOrphans(app)
		}
		return more
	}
	var cutoff = time.Now().Add(-time.Duration(app.cfg.Server.RetentionDays) * 24 * time.Hour).Unix()
	// Types with their own retention window are excluded from the global pass:
	// pruneByType applies each window, whether it is shorter OR longer than
	// retention_days. Without this, a person kept 30 days was deleted by the
	// 7-day global pass before its per-type window could ever apply.
	var perType []string
	for t := range app.cfg.Record.RetentionByType {
		perType = append(perType, t)
	}
	sort.Strings(perType)
	removed, more, err := pruneExpired(app, deadline, func(limit int) ([]Detection, error) {
		return listOldDetectionsExcluding(app.db, cutoff, perType, limit)
	})
	if err != nil {
		logIt(LERR, "prune query failed", map[string]string{"error": err.Error()})
	}
	// prune old raw ONVIF events as well (dedicated retention; 0 = keep forever)
	var evRemoved int64
	if eventsCutoff > 0 {
		evRemoved = pruneOnvifEvents(app, eventsCutoff)
	}
	pruneEmptyDirs(app.cfg.Server.DataDir + "/detections")
	logIt(LINFO, "prune pass complete", map[string]string{"retention_days": strconv.Itoa(app.cfg.Server.RetentionDays), "removed": strconv.Itoa(removed), "events_removed": strconv.FormatInt(evRemoved, 10)})
	if pruneByType(app, deadline) {
		more = true
	}
	diskGuardPrune(app)
	if !more {
		reconcileOrphans(app)
	}
	return more
}

// pruneByType enforces record.retention_by_type overrides: for each type with
// a custom window, unlocked rows ended before now-window are deleted
// until deadline; more reports that some are left. Types absent from the map
// follow the global retention; the global pass explicitly excludes types present
// here so a longer per-type window is not cut short by retention_days.
func pruneByType(app *App, deadline time.Time) (more bool) {
	var types []string
	for t := range app.cfg.Record.RetentionByType {
		types = append(types, t)
	}
	sort.Strings(types)
	for _, t := range types {
		var days = app.cfg.Record.RetentionByType[t]
		if days <= 0 {
			continue
		}
		var cutoff = time.Now().Add(-time.Duration(days) * 24 * time.Hour).Unix()
		n, left, err := pruneExpired(app, deadline, func(limit int) ([]Detection, error) {
			return listOldDetectionsByType(app.db, cutoff, t, limit)
		})
		if err != nil {
			logIt(LERR, "prune query failed", map[string]string{"type": t, "error": err.Error()})
		}
		more = more || left
		if n > 0 {
			logIt(LINFO, "per-type prune pass complete", map[string]string{"type": t, "days": strconv.Itoa(days), "removed": strconv.Itoa(n)})
		}
	}
	return more
}

// recordingsSizeBytes walks data_dir/detections and data_dir/manual (clips +
// snapshots) and returns the total size of the regular files found. Manual
// recordings count toward storage.max_size_gb too: they used to exceed the
// budget silently because only detections/ was walked.
func recordingsSizeBytes(app *App) int64 {
	var total int64
	for _, root := range []string{app.cfg.Server.DataDir + "/detections", app.cfg.Server.DataDir + "/manual"} {
		_ = filepath.WalkDir(root, func(_ string, de fs.DirEntry, err error) error {
			if err != nil || de.IsDir() {
				return nil
			}
			if info, ierr := de.Info(); ierr == nil && info.Mode().IsRegular() {
				total += info.Size()
			}
			return nil
		})
	}
	return total
}

// orphanGrace protects files that were just written but not yet linked in the
// DB (snapshot burst appending paths, clip being renamed into place).
const orphanGrace = 24 * time.Hour

// mediaRelKey reduces a media path to its part under data_dir
// ("detections/..." or "manual/..."). Rows store paths built from
// server.data_dir as it was spelled at the time ("./data", "/app/data", ...):
// comparing full paths would flag every file as an orphan after data_dir is
// re-spelled or the archive moved, and delete the whole archive.
func mediaRelKey(p string) string {
	var c = "/" + filepath.ToSlash(filepath.Clean(p))
	for _, root := range []string{"/detections/", "/manual/"} {
		if i := strings.LastIndex(c, root); i >= 0 {
			return c[i+1:]
		}
	}
	return ""
}

// reconcileOrphans removes media files that no detection row references and
// that are older than orphanGrace. Purging otherwise starts from DB rows, so a
// crash between row and file deletion (or a row deleted mid-burst) left files
// that were never reclaimed but still counted toward max_size_gb.
func reconcileOrphans(app *App) {
	if app == nil || app.db == nil || app.db.db == nil {
		return
	}
	var referenced = map[string]bool{}
	rows, err := app.db.db.Query("SELECT COALESCE(snapshot_path,''), COALESCE(clip_path,''), COALESCE(extra_snapshots,'') FROM detections")
	if err != nil {
		logIt(LWARN, "orphan scan failed", map[string]string{"error": err.Error()})
		return
	}
	var add = func(p string) {
		if k := mediaRelKey(p); k != "" {
			referenced[k] = true
		}
	}
	for rows.Next() {
		var snap, clip, extra string
		if serr := rows.Scan(&snap, &clip, &extra); serr != nil {
			rows.Close()
			logIt(LWARN, "orphan scan failed", map[string]string{"error": serr.Error()})
			return
		}
		add(snap)
		add(clip)
		for _, p := range strings.Split(extra, ",") {
			add(p)
		}
	}
	rows.Close()
	if rerr := rows.Err(); rerr != nil {
		logIt(LWARN, "orphan scan failed", map[string]string{"error": rerr.Error()})
		return
	}
	// Collect candidates first: if the DB references files but none of them
	// is found on disk, the paths do not line up (data_dir moved, DB restored
	// from elsewhere) and nothing is deleted.
	type orphan struct {
		path string
		size int64
	}
	var candidates []orphan
	var matched int
	var roots = []string{app.cfg.Server.DataDir + "/detections", app.cfg.Server.DataDir + "/manual"}
	for _, root := range roots {
		_ = filepath.WalkDir(root, func(p string, de fs.DirEntry, werr error) error {
			if werr != nil || de.IsDir() {
				return nil
			}
			if referenced[mediaRelKey(p)] {
				matched++
				return nil
			}
			info, ierr := de.Info()
			if ierr != nil || !info.Mode().IsRegular() {
				return nil
			}
			if time.Since(info.ModTime()) < orphanGrace {
				return nil
			}
			candidates = append(candidates, orphan{p, info.Size()})
			return nil
		})
	}
	if len(candidates) == 0 {
		return
	}
	if len(referenced) > 0 && matched == 0 {
		logIt(LWARN, "orphan reconciliation skipped: no DB path matches a file on disk", map[string]string{"candidates": strconv.Itoa(len(candidates))})
		return
	}
	var removed int
	var freed int64
	for _, o := range candidates {
		if os.Remove(o.path) == nil {
			removed++
			freed += o.size
			logIt(LDEBUG, "orphan file reclaimed", map[string]string{"path": o.path})
		}
	}
	for _, root := range roots {
		pruneEmptyDirs(root)
	}
	if removed > 0 {
		logIt(LINFO, "orphan reconciliation complete", map[string]string{"files": strconv.Itoa(removed), "freed_mb": strconv.FormatInt(freed/1e6, 10)})
	}
}

// diskGuardPrune enforces storage.max_disk_pct / min_free_gb (filesystem of
// data_dir) and storage.max_size_gb (total size of the recordings): when any
// threshold is breached, oldest unlocked detections are deleted (DB-first,
// bounded per pass) until back under, or nothing prunable remains. Locked
// recordings are never touched (they still count toward max_size_gb).
func diskGuardPrune(app *App) {
	var maxPct = app.cfg.Storage.MaxDiskPct
	var minGB = app.cfg.Storage.MinFreeGB
	var maxSize = int64(app.cfg.Storage.MaxSizeGB * 1e9)
	if maxPct <= 0 && minGB <= 0 && maxSize <= 0 {
		return
	}
	// The recordings size is walked once, then tracked in memory as rows are
	// deleted (a walk per deletion would be far too slow on a big archive).
	var recBytes int64
	if maxSize > 0 {
		recBytes = recordingsSizeBytes(app)
	}
	fsOver := func() (bool, string) {
		if maxPct <= 0 && minGB <= 0 {
			return false, ""
		}
		free, total := fsFreeTotal(app.cfg.Server.DataDir)
		if total <= 0 {
			return false, ""
		}
		var usedPct = int((total - free) * 100 / total)
		if maxPct > 0 && usedPct >= maxPct {
			return true, "max_disk_pct"
		}
		if minGB > 0 && float64(free) < minGB*1e9 {
			return true, "min_free_gb"
		}
		return false, ""
	}
	sizeOver := func() bool { return maxSize > 0 && recBytes > maxSize }
	fsBad, reason := fsOver()
	if !fsBad && !sizeOver() {
		return
	}
	if !fsBad {
		reason = "max_size_gb"
	}
	// All ended, oldest first (currently recording rows have future ended_at).
	const maxGuardPerPass = 500
	cands, err := listOldDetections(app.db, time.Now().Unix()+1, maxGuardPerPass)
	if err != nil || len(cands) == 0 {
		logIt(LWARN, "disk guard: threshold breached but nothing prunable (all locked/recording?)", map[string]string{"reason": reason})
		return
	}
	var removed int
	var freed int64
	for i := range cands {
		if i >= maxGuardPerPass {
			break
		}
		// The filesystem check is a statfs: re-evaluated every 50 rows; the
		// size check is in memory and exact, so it runs every row.
		if i%50 == 0 && i > 0 {
			fsBad, _ = fsOver()
		}
		if !fsBad && !sizeOver() {
			break
		}
		var d = cands[i]
		var sz = detectionSize(&d)
		if !pruneDeleteRow(app, d.id) {
			continue
		}
		deleteDetectionFiles(app, &d)
		recBytes -= sz
		freed += sz
		removed++
	}
	pruneEmptyDirs(app.cfg.Server.DataDir + "/detections")
	pruneEmptyDirs(app.cfg.Server.DataDir + "/manual")
	var fields = map[string]string{"reason": reason, "removed": strconv.Itoa(removed), "freed_mb": strconv.FormatInt(freed/1e6, 10)}
	if maxSize > 0 {
		fields["recordings_gb"] = strconv.FormatFloat(float64(recBytes)/1e9, 'f', 2, 64)
	}
	if fsBad, _ = fsOver(); fsBad || sizeOver() {
		logIt(LWARN, "disk guard: still over threshold after pass (locked rows or cap reached)", fields)
	} else {
		logIt(LWARN, "disk guard: pruned back under threshold", fields)
	}
}

// startPruneLoop runs retention pruning at boot, then daily, or again shortly
// after a pass that ran out of time.
// Without this, retention_days only takes effect on restart and disk grows
// unbounded between restarts. The disk guard (max_disk_pct / min_free_gb /
// max_size_gb) is
// an emergency brake, so it is also checked every 10 minutes: a busy camera
// (a 4 Mb/s stream is ~1.8 GB/h) can fill a small disk or overshoot
// max_size_gb long before the next daily pass. An hourly tick retries
// S3 uploads that failed (network/S3 outage) instead of leaving them pending
// until someone presses the retry button.
func startPruneLoop(app *App) {
	go func() {
		var retention = time.NewTimer(0)
		defer retention.Stop()
		var hourly = time.NewTicker(time.Hour)
		defer hourly.Stop()
		var guard = time.NewTicker(10 * time.Minute)
		defer guard.Stop()
		for {
			select {
			case <-retention.C:
				if pruneOnce(app) {
					logIt(LINFO, "prune pass out of time, resuming shortly", map[string]string{"resume_in": pruneResumeDelay.String()})
					retention.Reset(pruneResumeDelay)
				} else {
					retention.Reset(24 * time.Hour)
				}
			case <-guard.C:
				pruneMtx.Lock()
				diskGuardPrune(app)
				pruneMtx.Unlock()
			case <-hourly.C:
				s3RetryAuto(app)
			}
		}
	}()
}

// scanDetectionRows drains a detections cursor into []Detection.
func scanDetectionRows(rs *sql.Rows) ([]Detection, error) {
	var out []Detection
	for rs.Next() {
		var d Detection
		var locked sql.NullInt64
		var extra sql.NullString
		if serr := rs.Scan(&d.id, &d.cameraID, &d.camName, &d.detType, &d.confidence, &d.startedAt, &d.endedAt, &d.snapshotPath, &d.clipPath, &extra, &locked); serr != nil {
			return nil, serr
		}
		if extra.Valid {
			d.extraSnap = extra.String
		}
		if locked.Valid && locked.Int64 != 0 {
			d.locked = 1
		}
		out = append(out, d)
	}
	if rerr := rs.Err(); rerr != nil {
		return nil, rerr
	}
	return out, nil
}

// listOldDetectionsByType is listOldDetections restricted to one detection
// type (for record.retention_by_type overrides).
// limit <= 0 means no limit.
func listOldDetectionsByType(store *DB, cutoff int64, dtype string, limit int) ([]Detection, error) {
	var q = "SELECT id, camera_id, name, det_type, confidence, started_at, ended_at, snapshot_path, clip_path, extra_snapshots, locked FROM detections WHERE ended_at < ? AND det_type = ? AND (locked IS NULL OR locked=0) ORDER BY ended_at ASC LIMIT ?"
	if limit <= 0 {
		limit = -1 // SQLite: negative LIMIT = unbounded
	}
	rs, e := store.db.Query(q, cutoff, dtype, limit)
	if e != nil {
		return nil, e
	}
	defer rs.Close()
	return scanDetectionRows(rs)
}

// listOldDetections returns up to limit rows ended before cutoff, oldest
// first, excluding locked recordings. limit <= 0 means no limit.
func listOldDetections(store *DB, cutoff int64, limit int) ([]Detection, error) {
	return listOldDetectionsExcluding(store, cutoff, nil, limit)
}

// listOldDetectionsExcluding is listOldDetections with det_type NOT IN
// exclude. The global retention pass uses it so types with their own
// retention_by_type window are only pruned by pruneByType.
func listOldDetectionsExcluding(store *DB, cutoff int64, exclude []string, limit int) ([]Detection, error) {
	var q = "SELECT id, camera_id, name, det_type, confidence, started_at, ended_at, snapshot_path, clip_path, extra_snapshots, locked FROM detections WHERE ended_at < ? AND (locked IS NULL OR locked=0)"
	var args = []any{cutoff}
	if len(exclude) > 0 {
		q += " AND det_type NOT IN (" + strings.TrimSuffix(strings.Repeat("?,", len(exclude)), ",") + ")"
		for _, t := range exclude {
			args = append(args, t)
		}
	}
	q += " ORDER BY ended_at ASC LIMIT ?"
	if limit <= 0 {
		limit = -1 // SQLite: negative LIMIT = unbounded
	}
	args = append(args, limit)
	rs, e := store.db.Query(q, args...)
	if e != nil {
		return nil, e
	}
	defer rs.Close()
	return scanDetectionRows(rs)
}
