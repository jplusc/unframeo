// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/borje/unframeo/internal/frameo/frameotest"
)

func TestSendVideoExtractsThumbnailWhenOmitted(t *testing.T) {
	withConfig(t)
	frame := frameotest.New()
	server, code := startFakeFrame(t, frame)
	if _, err := runCLI(t, "-server", server, "pair", code); err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	video := filepath.Join(dir, "clip.mp4")
	videoBytes := bytes.Repeat([]byte{1}, 20000)
	if err := os.WriteFile(video, videoBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	wantThumb := bytes.Repeat([]byte{0x5A}, 1234)
	var calledWith string
	var tempDir string
	cleaned := false

	orig := extractThumbnail
	t.Cleanup(func() { extractThumbnail = orig })
	extractThumbnail = func(_ context.Context, path string) (string, func(), error) {
		calledWith = path
		d, err := os.MkdirTemp("", "unframeo-test-thumb-*")
		if err != nil {
			return "", func() {}, err
		}
		tempDir = d
		p := filepath.Join(d, "thumb.webp")
		if err := os.WriteFile(p, wantThumb, 0o600); err != nil {
			_ = os.RemoveAll(d)
			return "", func() {}, err
		}
		return p, func() {
			cleaned = true
			_ = os.RemoveAll(d)
		}, nil
	}

	out, err := runCLI(t, "-server", server, "-caption", "Auto", "send-video", video)
	if err != nil {
		t.Fatalf("send-video without thumbnail: %v", err)
	}
	if !strings.Contains(out, "Sent") {
		t.Errorf("no send reported:\n%s", out)
	}
	if calledWith != video {
		t.Errorf("extractor received %q, want %q", calledWith, video)
	}
	if !cleaned {
		t.Error("temporary thumbnail cleanup was not called")
	}
	if _, err := os.Stat(tempDir); !os.IsNotExist(err) {
		t.Errorf("temporary thumbnail directory %s still exists", tempDir)
	}

	got := frame.Photos()
	if len(got) != 1 {
		t.Fatalf("frame holds %d items, want 1", len(got))
	}
	if !bytes.Equal(got[0].Data, videoBytes) {
		t.Error("frame received different video bytes")
	}
	if len(got[0].Extras) != 1 || !bytes.Equal(got[0].Extras[0], wantThumb) {
		t.Error("frame did not receive the extracted thumbnail")
	}
	if ext := got[0].Media.GetExtra()[0].GetFileExtension(); ext != "webp" {
		t.Errorf("thumbnail extension = %q, want webp", ext)
	}
	if cap := got[0].Media.GetCaption(); cap != "Auto" {
		t.Errorf("caption = %q, want Auto", cap)
	}
}

func TestSendVideoStopsIfThumbnailExtractionFails(t *testing.T) {
	withConfig(t)
	frame := frameotest.New()
	server, code := startFakeFrame(t, frame)
	if _, err := runCLI(t, "-server", server, "pair", code); err != nil {
		t.Fatal(err)
	}

	orig := extractThumbnail
	t.Cleanup(func() { extractThumbnail = orig })
	extractThumbnail = func(context.Context, string) (string, func(), error) {
		return "", func() {}, errors.New("no ffmpeg")
	}

	if _, err := runCLI(t, "-server", server, "send-video", "clip.mp4"); err == nil || !strings.Contains(err.Error(), "no ffmpeg") {
		t.Fatalf("err = %v, want extraction failure", err)
	}
	if n := len(frame.Photos()); n != 0 {
		t.Errorf("failed extraction still reached the frame (%d items)", n)
	}
}

func makeThreeColorMP4(t *testing.T, ffmpeg string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "rgb.mp4")
	// 1s red, 1s green, 1s blue so the midpoint (1.5s) lands solidly on green.
	cmd := exec.Command(ffmpeg,
		"-v", "error", "-y",
		"-f", "lavfi", "-i", "color=c=red:s=64x64:d=1:r=10",
		"-f", "lavfi", "-i", "color=c=green:s=64x64:d=1:r=10",
		"-f", "lavfi", "-i", "color=c=blue:s=64x64:d=1:r=10",
		"-filter_complex", "[0:v][1:v][2:v]concat=n=3:v=1:a=0[v]",
		"-map", "[v]",
		"-c:v", "libx264", "-pix_fmt", "yuv420p", "-movflags", "+faststart",
		path,
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg failed to generate test clip: %v\n%s", err, out)
	}
	return path
}

func isWebP(b []byte) bool {
	return len(b) >= 12 && string(b[0:4]) == "RIFF" && string(b[8:12]) == "WEBP"
}

func TestExtractMidFrameThumbnailWithFFmpeg(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe not installed")
	}

	video := makeThreeColorMP4(t, ffmpeg)
	ctx := context.Background()

	mid := probeMidpoint(ctx, video)
	if mid < 1.2 || mid > 1.8 {
		t.Fatalf("probeMidpoint = %v, want ~1.5s", mid)
	}

	thumbPath, cleanup, err := extractMidFrameThumbnail(ctx, video)
	if err != nil {
		t.Fatalf("extractMidFrameThumbnail: %v", err)
	}
	thumbBytes, err := os.ReadFile(thumbPath)
	if err != nil {
		cleanup()
		t.Fatalf("reading thumbnail: %v", err)
	}
	if !isWebP(thumbBytes) {
		cleanup()
		t.Fatalf("extracted thumbnail is not a WebP image (%d bytes)", len(thumbBytes))
	}

	// Decode the extracted WebP to raw RGB24 to confirm it came from the green
	// middle second rather than the red start or blue end.
	rgb, err := exec.Command(ffmpeg, "-v", "error", "-i", thumbPath, "-f", "rawvideo", "-pix_fmt", "rgb24", "-").Output()
	cleanup()
	if err != nil {
		t.Fatalf("decoding extracted webp: %v", err)
	}
	if len(rgb) < 3 {
		t.Fatalf("decoded webp produced %d bytes", len(rgb))
	}
	r, g, b := rgb[0], rgb[1], rgb[2]
	if !(g > r+40 && g > b+40) {
		t.Errorf("mid-frame pixel RGB = (%d,%d,%d), want green-dominant", r, g, b)
	}
	if _, err := os.Stat(thumbPath); !os.IsNotExist(err) {
		t.Errorf("cleanup did not remove %s", thumbPath)
	}
}

func TestSendVideoAutoThumbnailEndToEndWithFFmpeg(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}

	withConfig(t)
	frame := frameotest.New()
	server, code := startFakeFrame(t, frame)
	if _, err := runCLI(t, "-server", server, "pair", code); err != nil {
		t.Fatal(err)
	}

	video := makeThreeColorMP4(t, ffmpeg)
	out, err := runCLI(t, "-server", server, "send-video", video)
	if err != nil {
		t.Fatalf("send-video: %v", err)
	}
	if !strings.Contains(out, "Sent") {
		t.Errorf("no send reported:\n%s", out)
	}
	got := frame.Photos()
	if len(got) != 1 || len(got[0].Extras) != 1 {
		t.Fatalf("frame holds %+v", got)
	}
	if !isWebP(got[0].Extras[0]) {
		t.Errorf("frame received non-WebP thumbnail (%d bytes)", len(got[0].Extras[0]))
	}
}
