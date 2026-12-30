// Copyright 2026 Google, LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     https://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package main

// Per-request clips. A Gemini request that points at a time range inside the whole
// proxy takes time in proportion to the proxy's size, while the same range sent
// as its own small file takes seconds. So each window, segment and the
// content-type check is cut out of the proxy with an ffmpeg stream copy (no
// re-encoding) and sent as its own file.
//
// A stream copy can only start on a keyframe. The cut starts exactly on the
// keyframe at or before the span start, found by probing the proxy, so the clip
// needs no MP4 edit list to hide frames before the span: clip time 0 is that
// keyframe. (The usual "-ss <start> -c copy" keeps the frames from the keyframe
// but hides them with an edit list, so where such a clip starts depends on
// whether the reader applies edit lists.)
//
// Time origin. The model counts time from the start of what it is shown, but
// "start" differs: for a range inside the whole proxy it is the start of the
// clipping interval, while for a clip it is the start of the file, even when
// the interval starts later (measured with gemini-3.8-flash). So a clip is
// always sent from its first frame, where both agree, and every request
// records the media time its model times count from (TimeOriginMs);
// mediaTimeMs and modelTimeMs convert between the two. Sending from the first
// frame shows the model the lead-in before the span (from the keyframe to the
// span start): window merging ignores it, and a segment is sent as a clip only
// when its lead-in is at most maxSegmentLeadInMs.
//
// Clips are stored under _derived/clips/<file>/ in the analyzed media's bucket,
// so the analysis workflow never analyzes them, deleted immediately after each
// request completes (cleanupClip), and swept again when the job ends (delete_clips).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"math/big"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"cloud.google.com/go/storage"
	"github.com/GoogleCloudPlatform/media-search-solution/analyze/common"
	"github.com/GoogleCloudPlatform/media-search-solution/pkg/cloud"
	"google.golang.org/api/iterator"
)

const (
	// clipTailMs is copied past the end of the span, so the frames just before
	// it are complete: a stream copy stops in decode order, which can drop
	// reordered B-frames right at the cut.
	clipTailMs = 1000
	// keyframeSlackMs lets the start probe pick a keyframe up to 1 ms after the
	// span start. Frame times are rounded to milliseconds, so a span that starts
	// on a keyframe can start a fraction of a millisecond before it.
	keyframeSlackMs = 1
	// clipStartToleranceMicros is how far from clip time 0 the clip's first
	// video frame may be (an exact cut puts it at 0).
	clipStartToleranceMicros = 1000
	// maxSegmentLeadInMs is the longest lead-in (from the clip's keyframe to the
	// segment start) for which a segment is sent as a clip. The model sees the
	// lead-in, which belongs to the previous segment; with a longer one the
	// segment is sent as a range inside the whole file. Most segments start on
	// a shot cut, where the encoder usually put a keyframe.
	maxSegmentLeadInMs = 1000
	// anyLeadIn sends a clip whatever its lead-in (windows and chunks, whose
	// merge ignores the lead-in).
	anyLeadIn = -1
	// clipFFTimeout bounds each ffprobe/ffmpeg invocation so a stalled FUSE read
	// cannot block a worker until the 3-hour Cloud Run task timeout.
	clipFFTimeout = 2 * time.Minute
	// clipDeleteTimeout bounds best-effort per-request clip cleanup in GCS.
	clipDeleteTimeout = 15 * time.Second

	// The first video packet after seeking to a time: the keyframe at or before it.
	keyframeProbeArgs = "-v error -select_streams v:0 -read_intervals %s -show_entries packet=pts,flags:stream=time_base -of json %s"
	// Stream copy of the first video track and, if there is one, the first audio track.
	clipCutArgs = "-v error -y -ss %s -i %s -t %s -map 0:v:0 -map 0:a:0? -c copy -movflags +faststart %s"
	// The clip's first video packet and its duration.
	clipProbeArgs = "-v error -select_streams v:0 -read_intervals %+#1 -show_entries packet=pts_time,flags:format=duration -of json %s"
)

var (
	// errNoVideo means the media has no video stream, so there is nothing to cut on.
	errNoVideo = errors.New("no video stream")
	// errLongLeadIn means the clip would start too long before the span.
	errLongLeadIn = errors.New("the clip would start too early")
)

// clipSegments reports whether window, segment and content-type requests send
// their own clip: [segmentation] clip_segments, true unless set to false.
func clipSegments(s cloud.Segmentation) bool {
	return s.ClipSegments == nil || *s.ClipSegments
}

// mediaTimeMs converts a time the model reported in a request into media
// time; originMs is the request's time origin (GenerateContentConfig.TimeOriginMs).
// This and modelTimeMs are the only conversions between the two time bases.
func mediaTimeMs(originMs, modelMs int64) int64 {
	return originMs + modelMs
}

// modelTimeMs converts a media time into the time the model uses in a
// request with the time origin originMs, for times put in its prompt.
func modelTimeMs(originMs, mediaMs int64) int64 {
	return mediaMs - originMs
}

// clipOutcome is how a request was sent.
type clipOutcome int

const (
	clipOff        clipOutcome = iota // clips are turned off: a range inside the whole file
	clipSent                          // its own clip, from the clip's first frame
	clipLongLeadIn                    // the clip would start too early: a range inside the whole file
	clipFailed                        // no clip could be made: a range inside the whole file
)

// useClip points req, a request for the media span [startMs, endMs) that is
// set up as a range inside the whole file (offsets and TimeOriginMs startMs),
// at its own clip named name, sent from the clip's first frame: the offsets
// become 0 to the span end and the time origin is the clip's keyframe. If the
// keyframe is more than maxLeadInMs before startMs (anyLeadIn: no limit), or
// the clip can't be made, req keeps the whole file.
// Callers should defer cleanupClip(&genaiRunConfig.BasicRunConfig, name, outcome)
// so each clip is removed from GCS as soon as its request finishes.
func useClip(genaiRunConfig *common.GenaiRunConfig, req *common.GenerateContentConfig, name string, startMs, endMs, maxLeadInMs int64) clipOutcome {
	if !clipSegments(genaiRunConfig.CloudConfig.Segmentation) {
		return clipOff
	}
	c, err := makeClip(&genaiRunConfig.BasicRunConfig, name, startMs, endMs, maxLeadInMs)
	if errors.Is(err, errLongLeadIn) {
		log.Printf("%s: %v; sending the range inside the whole file", clipLabel(name), err)
		return clipLongLeadIn
	}
	if err != nil {
		log.Printf("Warning: no clip for %s (%d-%d ms), sending the range inside the whole file: %v", clipLabel(name), startMs, endMs, err)
		return clipFailed
	}
	fromClipStart(req, c, endMs)
	return clipSent
}

// cleanupClip deletes clip name from GCS when outcome is clipSent. Call via
// defer right after useClip so clips are freed as soon as each request ends,
// even if the request fails or the context is cancelled.
func cleanupClip(cfg *common.BasicRunConfig, name string, outcome clipOutcome) {
	if outcome != clipSent {
		return
	}
	base := cfg.Ctx
	if base == nil {
		base = context.Background()
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(base), clipDeleteTimeout)
	defer cancel()
	object := clipObject(cfg, name)
	if err := cfg.GetStorageClient().Bucket(cfg.InputBucket).Object(object).Delete(ctx); err != nil && !errors.Is(err, storage.ErrObjectNotExist) {
		log.Printf("Warning: could not delete clip %s: %v", object, err)
	}
}

// fromClipStart points req at clip c, sent from its first frame: offsets from 0
// to the span end endMs, and the clip's keyframe as the time origin. Whole-file
// second offsets are cleared so clipInterval can never fall back to them.
//
// go-genai v1.79.1 serializes VideoMetadata offsets with %.0fs
// (googleapis/go-genai#1160), so nearest-second rounding could stop a clipped
// request up to 0.5 s before the span ends. Because clips run clipTailMs (1 s)
// past the span end, rounding end up to the next whole second (capped at the
// clip's duration) keeps the whole span inside the request. Whole-file range
// requests are left as-is (pre-existing v1.2.0 behaviour).
func fromClipStart(req *common.GenerateContentConfig, c clip, endMs int64) {
	req.FileURI = c.URI
	req.StartOffset, req.EndOffset = 0, 0
	end := c.endOffsetMs(endMs)
	end = min((end+999)/1000*1000, c.DurationMicros/1000)
	req.StartOffsetMs, req.EndOffsetMs = 0, end
	req.TimeOriginMs = c.originMs()
}

// clipLabel names a clip in log lines: segment clips are named by sequence number.
func clipLabel(name string) string {
	if _, err := strconv.Atoi(name); err == nil {
		return "Segment " + name
	}
	return "Clip " + name
}

// checkLeadIn returns errLongLeadIn when a clip starting at originMicros would
// start more than maxLeadInMs before startMs (anyLeadIn: no limit).
func checkLeadIn(originMicros, startMs, maxLeadInMs int64) error {
	leadIn := startMs*1000 - originMicros
	if maxLeadInMs != anyLeadIn && leadIn > maxLeadInMs*1000 {
		return fmt.Errorf("%w: its keyframe is %.3f s before the start (limit %.3f s)", errLongLeadIn, float64(leadIn)/1e6, float64(maxLeadInMs)/1000)
	}
	return nil
}

// clipStats counts how a step's requests were sent. It is safe for concurrent use.
type clipStats struct {
	sent, longLeadIn, failed, off atomic.Int64
}

func (s *clipStats) add(o clipOutcome) {
	if s == nil {
		return
	}
	switch o {
	case clipSent:
		s.sent.Add(1)
	case clipLongLeadIn:
		s.longLeadIn.Add(1)
	case clipFailed:
		s.failed.Add(1)
	default:
		s.off.Add(1)
	}
}

func (s *clipStats) String() string {
	whole := s.longLeadIn.Load() + s.failed.Load() + s.off.Load()
	return fmt.Sprintf("%d sent as clips, %d as ranges inside the whole file (%d with a lead-in over %d ms, %d where the clip failed, %d with clips off)",
		s.sent.Load(), whole, s.longLeadIn.Load(), maxSegmentLeadInMs, s.failed.Load(), s.off.Load())
}

// clip is a span of the analyzed media cut out as its own file.
type clip struct {
	URI            string // gs:// URI of the clip
	OriginMicros   int64  // media time at clip time 0: the keyframe at or before the span start
	DurationMicros int64  // length of the clip
}

// originMs is the clip's origin in milliseconds: the time origin of a request
// that sends the clip from its first frame.
func (c clip) originMs() int64 {
	return microsToMs(c.OriginMicros)
}

// endOffsetMs returns the media time endMs as an offset into the clip,
// rounded to milliseconds. An end past the clip (a span that runs to the end
// of the media) becomes the clip's end.
func (c clip) endOffsetMs(endMs int64) int64 {
	return min(microsToMs(endMs*1000-c.OriginMicros), c.DurationMicros/1000)
}

// covers checks that the clip holds the media span [startMs, endMs): it starts
// at or before the span (within keyframeSlackMs), runs past the span start, and
// produces a positive clipping interval endOffsetMs.
func (c clip) covers(startMs, endMs int64) error {
	if c.OriginMicros > (startMs+keyframeSlackMs)*1000 {
		return fmt.Errorf("clip starts at %d µs, after the span start %d ms", c.OriginMicros, startMs)
	}
	if endMs <= startMs || startMs*1000-c.OriginMicros >= c.DurationMicros || c.endOffsetMs(endMs) <= 0 {
		return fmt.Errorf("clip of %d µs from %d µs doesn't reach the span %d-%d ms", c.DurationMicros, c.OriginMicros, startMs, endMs)
	}
	return nil
}

func microsToMs(us int64) int64 {
	return int64(math.Round(float64(us) / 1000))
}

// formatMicros renders a non-negative time in microseconds as seconds for ffmpeg.
func formatMicros(us int64) string {
	if us < 0 {
		us = 0
	}
	return fmt.Sprintf("%d.%06d", us/1_000_000, us%1_000_000)
}

// keyframeTime is a keyframe's presentation time, pts × num/den seconds.
type keyframeTime struct {
	pts, num, den int64
}

// micros returns the time in microseconds, rounded up, so that seeking to it
// lands on this keyframe and never on the one before. Uses big.Int so large
// PTS values or nanosecond time bases cannot overflow int64.
func (k keyframeTime) micros() int64 {
	n := new(big.Int).Mul(big.NewInt(k.pts), big.NewInt(k.num))
	n.Mul(n, big.NewInt(1_000_000))
	q, r := new(big.Int).QuoRem(n, big.NewInt(k.den), new(big.Int)) // truncates toward zero: ceiling for negative n
	if r.Sign() > 0 {
		q.Add(q, big.NewInt(1))
	}
	return q.Int64()
}

// parseRational parses a time base such as "1/12800".
func parseRational(s string) (int64, int64, error) {
	num, den, ok := strings.Cut(s, "/")
	if !ok {
		return 0, 0, fmt.Errorf("invalid time base %q", s)
	}
	n, err1 := strconv.ParseInt(num, 10, 64)
	d, err2 := strconv.ParseInt(den, 10, 64)
	if err1 != nil || err2 != nil || n <= 0 || d <= 0 {
		return 0, 0, fmt.Errorf("invalid time base %q", s)
	}
	return n, d, nil
}

// parseKeyframeProbe reads the keyframe from ffprobe's output for keyframeProbeArgs.
func parseKeyframeProbe(out string) (keyframeTime, error) {
	var raw struct {
		Packets []struct {
			PTS   *int64 `json:"pts"`
			Flags string `json:"flags"`
		} `json:"packets"`
		Streams []struct {
			TimeBase string `json:"time_base"`
		} `json:"streams"`
	}
	if err := json.Unmarshal([]byte(out), &raw); err != nil {
		return keyframeTime{}, fmt.Errorf("parse ffprobe output: %w", err)
	}
	if len(raw.Streams) == 0 || len(raw.Packets) == 0 {
		return keyframeTime{}, errNoVideo
	}
	p := raw.Packets[0]
	if p.PTS == nil || !strings.Contains(p.Flags, "K") {
		return keyframeTime{}, fmt.Errorf("first video packet after the seek isn't a keyframe with a time (flags %q)", p.Flags)
	}
	num, den, err := parseRational(raw.Streams[0].TimeBase)
	if err != nil {
		return keyframeTime{}, err
	}
	return keyframeTime{*p.PTS, num, den}, nil
}

// clipProbe is what ffprobe reports for a clip (clipProbeArgs).
type clipProbe struct {
	FirstPTSMicros int64 // presentation time of the first video packet
	FirstKeyframe  bool  // that packet is a keyframe
	FirstHidden    bool  // that packet is hidden by an edit list (flag D)
	DurationMicros int64
}

func parseClipProbe(out string) (clipProbe, error) {
	var raw struct {
		Packets []struct {
			PTSTime string `json:"pts_time"`
			Flags   string `json:"flags"`
		} `json:"packets"`
		Format struct {
			Duration string `json:"duration"`
		} `json:"format"`
	}
	if err := json.Unmarshal([]byte(out), &raw); err != nil {
		return clipProbe{}, fmt.Errorf("parse ffprobe output: %w", err)
	}
	if len(raw.Packets) == 0 {
		return clipProbe{}, errors.New("clip has no video packets")
	}
	pts, err := strconv.ParseFloat(raw.Packets[0].PTSTime, 64)
	if err != nil {
		return clipProbe{}, fmt.Errorf("invalid first packet time %q", raw.Packets[0].PTSTime)
	}
	d, err := strconv.ParseFloat(raw.Format.Duration, 64)
	if err != nil {
		return clipProbe{}, fmt.Errorf("invalid clip duration %q", raw.Format.Duration)
	}
	return clipProbe{
		FirstPTSMicros: int64(math.Round(pts * 1e6)),
		FirstKeyframe:  strings.Contains(raw.Packets[0].Flags, "K"),
		FirstHidden:    strings.Contains(raw.Packets[0].Flags, "D"),
		DurationMicros: int64(math.Round(d * 1e6)),
	}, nil
}

// check confirms the clip starts the way the cut intended: its first video
// packet is a keyframe at time 0 that no edit list hides.
func (p clipProbe) check() error {
	if !p.FirstKeyframe || p.FirstHidden || abs64(p.FirstPTSMicros) > clipStartToleranceMicros {
		return fmt.Errorf("clip doesn't start on its keyframe (first video packet at %d µs, keyframe %v, hidden %v)", p.FirstPTSMicros, p.FirstKeyframe, p.FirstHidden)
	}
	if p.DurationMicros <= 0 {
		return fmt.Errorf("invalid clip duration %d µs", p.DurationMicros)
	}
	return nil
}

func runFFCtx(ctx context.Context, bin, template string, values ...string) (stdout, stderr string, err error) {
	args, err := common.BuildCommandArgs(template, values...)
	if err != nil {
		return "", "", err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithTimeout(ctx, clipFFTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, args...)
	var so, se strings.Builder
	cmd.Stdout, cmd.Stderr = &so, &se
	err = cmd.Run()
	return so.String(), se.String(), err
}

// keyframeBefore returns the media time, in microseconds, of the keyframe at
// or before startMs in src (within keyframeSlackMs after it): where a clip of
// a span starting at startMs starts.
func keyframeBefore(ctx context.Context, src string, startMs int64) (int64, error) {
	if startMs < 0 {
		return 0, fmt.Errorf("invalid span start %d ms", startMs)
	}
	interval := formatMicros((startMs+keyframeSlackMs)*1000) + "%+#1"
	out, se, err := runFFCtx(ctx, ffprobePath(), keyframeProbeArgs, interval, src)
	if err != nil {
		return 0, fmt.Errorf("find keyframe: %w: %s", err, tail(se, maxStoredErrorBytes))
	}
	kf, err := parseKeyframeProbe(out)
	if err != nil {
		return 0, err
	}
	return max(kf.micros(), 0), nil
}

// cutClipAt cuts the span [startMs, endMs) from src into dst starting at
// originMicros (found with keyframeBefore), verifying the clip starts cleanly
// on its keyframe and covers the span.
func cutClipAt(ctx context.Context, src, dst string, originMicros, startMs, endMs int64) (clip, error) {
	if endMs <= startMs {
		return clip{}, fmt.Errorf("invalid span %d-%d ms", startMs, endMs)
	}
	if originMicros < 0 || originMicros > (startMs+keyframeSlackMs)*1000 {
		return clip{}, fmt.Errorf("clip origin %d µs out of range for span start %d ms", originMicros, startMs)
	}
	c := clip{OriginMicros: originMicros}
	length := (endMs+clipTailMs)*1000 - c.OriginMicros
	if length <= 0 {
		return clip{}, fmt.Errorf("non-positive clip length %d µs for span %d-%d ms from %d µs", length, startMs, endMs, c.OriginMicros)
	}
	if _, se, err := runFFCtx(ctx, ffmpegPath(), clipCutArgs, formatMicros(c.OriginMicros), src, formatMicros(length), dst); err != nil {
		return clip{}, fmt.Errorf("cut: %w: %s", err, tail(se, maxStoredErrorBytes))
	}
	out, se, err := runFFCtx(ctx, ffprobePath(), clipProbeArgs, dst)
	if err != nil {
		return clip{}, fmt.Errorf("probe clip: %w: %s", err, tail(se, maxStoredErrorBytes))
	}
	p, err := parseClipProbe(out)
	if err != nil {
		return clip{}, err
	}
	if err := p.check(); err != nil {
		return clip{}, err
	}
	c.DurationMicros = p.DurationMicros
	if err := c.covers(startMs, endMs); err != nil {
		return clip{}, err
	}
	return c, nil
}

// cutClipToTemp cuts the span from the keyframe at originMicros into a new
// local temporary file. The caller removes the file; on error there is no
// file left.
func cutClipToTemp(ctx context.Context, src string, originMicros, startMs, endMs int64) (string, clip, error) {
	tmp, err := os.CreateTemp("", "clip-*.mp4")
	if err != nil {
		return "", clip{}, err
	}
	path := tmp.Name()
	tmp.Close()
	c, err := cutClipAt(ctx, src, path, originMicros, startMs, endMs)
	if err != nil {
		os.Remove(path)
		return "", clip{}, err
	}
	return path, c, nil
}

// clipPrefix is the object prefix of the analyzed media's clips. It ends with a
// slash, so it never matches another file's clips.
//
// NOTE (Eventarc / Workflows fan-out): Clips currently live under _derived/clips/
// in InputBucket so no Terraform changes are required (analyze-workflow skips
// ^_derived/ objects on step 2). Each clip upload still triggers one skipped
// workflow execution (~170 per feature film). If that workflow noise or step
// volume ever becomes an issue, move temporary clips to a dedicated untriggered
// scratch GCS bucket (with a 1-day lifecycle Delete rule) and point makeClip,
// cleanupClip and delete_clips at that bucket (e.g. via a CLIP_BUCKET env var).
func clipPrefix(cfg *common.BasicRunConfig) string {
	return common.DerivedPrefix + "clips/" + cfg.InputFile + "/"
}

// clipObject is the object name of the clip called name.
func clipObject(cfg *common.BasicRunConfig, name string) string {
	return clipPrefix(cfg) + name + ".mp4"
}

// makeClip cuts the media span [startMs, endMs) into the clip called name and
// stores it next to the media. It returns errLongLeadIn, without cutting, when
// the clip would start more than maxLeadInMs before startMs (see checkLeadIn).
func makeClip(cfg *common.BasicRunConfig, name string, startMs, endMs, maxLeadInMs int64) (clip, error) {
	src, err := inputPath(cfg)
	if err != nil {
		return clip{}, err
	}
	origin, err := keyframeBefore(cfg.Ctx, src, startMs)
	if err != nil {
		return clip{}, err
	}
	if err := checkLeadIn(origin, startMs, maxLeadInMs); err != nil {
		return clip{}, err
	}
	local, c, err := cutClipToTemp(cfg.Ctx, src, origin, startMs, endMs)
	if err != nil {
		return clip{}, err
	}
	defer os.Remove(local)
	object := clipObject(cfg, name)
	if err := uploadFile(cfg, local, object, common.GENAI_INPUT_FILE_TYPE); err != nil {
		return clip{}, fmt.Errorf("upload %s: %w", object, err)
	}
	c.URI = "gs://" + cfg.InputBucket + "/" + object
	return c, nil
}

func uploadFile(cfg *common.BasicRunConfig, path, object, contentType string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	// Cancel a child context on copy error so GCS aborts the upload instead of
	// finalizing a truncated object when w.Close() is called.
	ctx, cancel := context.WithCancel(cfg.Ctx)
	defer cancel()
	w := cfg.GetStorageClient().Bucket(cfg.InputBucket).Object(object).NewWriter(ctx)
	w.ContentType = contentType
	if _, err := io.Copy(w, f); err != nil {
		cancel()
		_ = w.Close()
		return err
	}
	return w.Close()
}

// delete_clips sweeps any remaining clips for the analyzed media when the job
// ends (e.g. leftovers from a prior crashed attempt). Normal runs delete each
// clip right after its request via cleanupClip.
func delete_clips(cfg *common.BasicRunConfig) {
	prefix := clipPrefix(cfg)
	bucket := cfg.GetStorageClient().Bucket(cfg.InputBucket)
	var names []string
	it := bucket.Objects(cfg.Ctx, &storage.Query{Prefix: prefix})
	for {
		attrs, err := it.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			log.Printf("Warning: could not list clips under %s: %v", prefix, err)
			return
		}
		names = append(names, attrs.Name)
	}
	n, err := deleteObjects(cfg.Ctx, names, func(ctx context.Context, name string) error {
		err := bucket.Object(name).Delete(ctx)
		if errors.Is(err, storage.ErrObjectNotExist) {
			return nil
		}
		return err
	})
	if err != nil {
		log.Printf("Warning: deleted %d of %d clips under %s: %v", n, len(names), prefix, err)
		return
	}
	if n > 0 {
		log.Printf("Deleted %d leftover clips under %s", n, prefix)
	}
}

// deleteObjects deletes each named object, carrying on past failures. It
// returns how many were deleted and the first error.
func deleteObjects(ctx context.Context, names []string, del func(context.Context, string) error) (int, error) {
	n := 0
	var firstErr error
	for _, name := range names {
		if err := del(ctx, name); err != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("delete %s: %w", name, err)
			}
			continue
		}
		n++
	}
	return n, firstErr
}
