package main

import (
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bluenviron/gortsplib/v5"
	"github.com/bluenviron/gortsplib/v5/pkg/base"
	"github.com/bluenviron/gortsplib/v5/pkg/description"
	"github.com/bluenviron/gortsplib/v5/pkg/format"
)

// testCamera is an RTSP server that plays the same access units to each client,
// 90000/4 clock ticks apart.
type testCamera struct {
	srv    *gortsplib.Server
	stream *gortsplib.ServerStream
	desc   *description.Session
	h264   *format.H264
	aus    [][][]byte
	port   int
	plays  atomic.Int32
}

func newTestCamera(t *testing.T, sps, pps []byte, aus [][][]byte) *testCamera {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var c = &testCamera{aus: aus, port: l.Addr().(*net.TCPAddr).Port}
	_ = l.Close()
	c.h264 = &format.H264{PayloadTyp: 96, SPS: sps, PPS: pps, PacketizationMode: 1}
	c.desc = &description.Session{Medias: []*description.Media{{Type: description.MediaTypeVideo, Formats: []format.Format{c.h264}}}}
	c.srv = &gortsplib.Server{Handler: c, RTSPAddress: net.JoinHostPort("127.0.0.1", strconv.Itoa(c.port))}
	if err := c.srv.Start(); err != nil {
		t.Fatal(err)
	}
	c.stream = &gortsplib.ServerStream{Server: c.srv, Desc: c.desc}
	if err := c.stream.Initialize(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.srv.Close)
	return c
}

func (c *testCamera) url() string { return "rtsp://127.0.0.1:" + strconv.Itoa(c.port) + "/cam0" }

func (c *testCamera) OnDescribe(*gortsplib.ServerHandlerOnDescribeCtx) (*base.Response, *gortsplib.ServerStream, error) {
	return &base.Response{StatusCode: base.StatusOK}, c.stream, nil
}

func (c *testCamera) OnSetup(*gortsplib.ServerHandlerOnSetupCtx) (*base.Response, *gortsplib.ServerStream, error) {
	return &base.Response{StatusCode: base.StatusOK}, c.stream, nil
}

func (c *testCamera) OnPlay(*gortsplib.ServerHandlerOnPlayCtx) (*base.Response, error) {
	if c.plays.Add(1) == 1 {
		go c.play()
	}
	return &base.Response{StatusCode: base.StatusOK}, nil
}

func (c *testCamera) play() {
	enc, err := c.h264.CreateEncoder()
	if err != nil {
		panic(err)
	}
	time.Sleep(100 * time.Millisecond)
	for i, au := range c.aus {
		pkts, err := enc.Encode(au)
		if err != nil {
			panic(err)
		}
		for _, p := range pkts {
			p.Timestamp = uint32(i) * 22500
			_ = c.stream.WritePacketRTP(c.desc.Medias[0], p)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// record.mode "event" on a camera that sends its SPS/PPS in the SDP only, with
// a damaged frame: the clip keeps the camera's timing.
func TestEventClipTiming(t *testing.T) {
	const frames = 12
	var aus [][][]byte
	var sps, pps []byte
	for i := range frames {
		var au = testIDRAU(t, uint8(40+10*i))
		sps, pps = au[0], au[1]
		aus = append(aus, au[2:])
		if i == 5 {
			aus = append(aus, [][]byte{{0x41}}) // cut short: no slice header
		}
	}
	var cam = newTestCamera(t, sps, pps, aus)
	var out = filepath.Join(t.TempDir(), "out.mp4")
	if err := recordClipGo(cam.url(), 1, out); err != nil {
		t.Fatal(err)
	}
	n, dur, err := mp4VideoInfo(out)
	if err != nil {
		t.Fatal(err)
	}
	// 13 frames 250 ms apart, one of them damaged; the last lasts 33 ms.
	if n != frames || (dur-3033*time.Millisecond).Abs() > 50*time.Millisecond {
		t.Fatalf("%d frames, %s; want %d frames, 3.03s", n, dur, frames)
	}
}

// The pre-event buffer records straight from the camera while go2rtc is down,
// and through go2rtc again once it is back.
func TestBufferFollowsGo2rtc(t *testing.T) {
	var au = testIDRAU(t, 100)
	var cam = newTestCamera(t, au[0], au[1], [][][]byte{au})
	var relay = newTestCamera(t, au[0], au[1], [][][]byte{au})
	var app, _ = testStore(t)
	app.cfg.Stream.RtspPort = relay.port
	// Not t.TempDir, and not restored: the recorder never stops.
	dir, err := os.MkdirTemp("", "taponvr-buffer")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	bufferSourceCheck, bufferRelayGrace = 100*time.Millisecond, 300*time.Millisecond
	var setRelay = func(cmd *exec.Cmd) {
		streamCmdMtx.Lock()
		streamCmd = cmd
		streamCmdMtx.Unlock()
	}
	t.Cleanup(func() { setRelay(nil) })
	var b = &CameraBuffer{camID: "cam0", cam: &CameraCfg{RtspURL: cam.url()}, dir: dir, segSec: 1}
	var wait = func(what string, ok func() bool) {
		t.Helper()
		for range 150 {
			if ok() {
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
		t.Fatal("timeout: " + what)
	}
	go bufferRecorder(app, b)
	wait("direct recording", func() bool { return cam.plays.Load() == 1 })
	b.pin() // a clip is being assembled: no switch yet
	setRelay(&exec.Cmd{})
	time.Sleep(500 * time.Millisecond)
	if relay.plays.Load() != 0 {
		t.Fatal("switched during a clip")
	}
	b.unpin()
	wait("switch to go2rtc", func() bool { return relay.plays.Load() == 1 })
	setRelay(nil)
	relay.srv.Close()
	wait("back to the camera", func() bool { return cam.plays.Load() == 2 })
}
