// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
)

// extractThumbnail produces a still image for a video when the caller did not
// supply one. Tests replace it so they do not depend on ffmpeg being installed.
var extractThumbnail = extractMidFrameThumbnail

// extractMidFrameThumbnail pulls a webp frame from the midpoint of videoPath
// into a temporary directory using ffprobe and ffmpeg. If ffprobe cannot
// determine a duration or seeking to the midpoint produces no frame, it falls
// back to the first frame. The returned cleanup removes the temporary
// directory and is always safe to call.
func extractMidFrameThumbnail(ctx context.Context, videoPath string) (string, func(), error) {
	nothing := func() {}
	if err := checkVideoFile(videoPath); err != nil {
		return "", nothing, err
	}

	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		return "", nothing, errors.New("ffmpeg is required to extract a thumbnail when none is given (or pass a thumbnail file explicitly)")
	}

	dir, err := os.MkdirTemp("", "unframeo-thumb-*")
	if err != nil {
		return "", nothing, err
	}
	cleanup := func() { _ = os.RemoveAll(dir) }
	out := filepath.Join(dir, "thumb.webp")

	mid := probeMidpoint(ctx, videoPath)
	if mid > 0 {
		if err := renderThumbnail(ctx, ffmpeg, videoPath, out, mid); err == nil {
			return out, cleanup, nil
		}
		if ctx.Err() != nil {
			cleanup()
			return "", nothing, ctx.Err()
		}
		// Fast input seeking to the exact midpoint can yield no frame on very
		// short or oddly muxed clips; try the first frame before giving up.
		_ = os.Remove(out)
	}
	if err := renderThumbnail(ctx, ffmpeg, videoPath, out, 0); err != nil {
		cleanup()
		return "", nothing, err
	}
	return out, cleanup, nil
}

// checkVideoFile verifies the video path exists, is a readable non-empty file,
// and fits the protocol's 32-bit size limit before invoking ffmpeg or dialling
// a frame.
func checkVideoFile(path string) error {
	st, err := os.Stat(path)
	if err != nil {
		return err
	}
	if st.IsDir() {
		return fmt.Errorf("%s is a directory, not a video", path)
	}
	if st.Size() == 0 {
		return fmt.Errorf("%s is empty", path)
	}
	if st.Size() > math.MaxInt32 {
		return fmt.Errorf("%s is %d bytes, larger than the protocol can describe", path, st.Size())
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	return f.Close()
}

// probeMidpoint asks ffprobe for the video's duration and returns half of it in
// seconds, or 0 if ffprobe is unavailable or cannot determine a positive
// duration.
func probeMidpoint(ctx context.Context, videoPath string) float64 {
	ffprobe, err := exec.LookPath("ffprobe")
	if err != nil {
		return 0
	}
	cmd := exec.CommandContext(ctx, ffprobe,
		"-v", "error",
		"-show_entries", "format=duration",
		"-of", "default=noprint_wrappers=1:nokey=1",
		videoPath,
	)
	out, err := cmd.Output()
	if err != nil {
		return 0
	}
	dur, err := strconv.ParseFloat(strings.TrimSpace(string(out)), 64)
	if err != nil || math.IsNaN(dur) || math.IsInf(dur, 0) || dur <= 0 {
		return 0
	}
	return dur / 2
}

// renderThumbnail extracts a single webp frame from videoPath at atSeconds
// (or the beginning when atSeconds <= 0) into outPath.
func renderThumbnail(ctx context.Context, ffmpeg, videoPath, outPath string, atSeconds float64) error {
	args := []string{"-v", "error", "-y"}
	if atSeconds > 0 {
		args = append(args, "-ss", strconv.FormatFloat(atSeconds, 'f', 3, 64))
	}
	args = append(args, "-i", videoPath, "-frames:v", "1", "-c:v", "libwebp", "-quality", "85", outPath)

	var stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, ffmpeg, args...)
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return fmt.Errorf("extracting thumbnail for %s with ffmpeg: %w: %s", videoPath, err, msg)
		}
		return fmt.Errorf("extracting thumbnail for %s with ffmpeg: %w", videoPath, err)
	}
	st, err := os.Stat(outPath)
	if err != nil || st.Size() == 0 {
		return fmt.Errorf("extracting thumbnail for %s with ffmpeg: no frame produced", videoPath)
	}
	return nil
}
