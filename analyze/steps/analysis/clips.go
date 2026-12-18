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
// re-encoding) and sent as its own file, with the clipping interval relative
// to the clip.
//
// A stream copy can only start on a keyframe. The cut starts exactly on the
// keyframe at or before the span start, found by probing the proxy, so the clip
// needs no MP4 edit list to hide frames before the span: clip time 0 is that
// keyframe, and an offset into the clip is the media time minus the keyframe
// time. (The usual "-ss <start> -c copy" keeps the frames from the keyframe but
// hides them with an edit list, so where such a clip starts depends on whether
// the reader applies edit lists.)
//
// Clips are stored under _derived/clips/<file>/ in the analyzed media's bucket,
// so the analysis workflow never analyzes them, and deleted when the job ends.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"os"
	"strconv"
	"strings"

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

	// The first video packet after seeking to a time: the keyframe at or before it.
	keyframeProbeArgs = "-v error -select_streams v:0 -read_intervals %s -show_entries packet=pts,flags:stream=time_base -of json %s"
	// Stream copy of the first video track and, if there is one, the first audio track.
	clipCutArgs = "-v error -y -ss %s -i %s -t %s -map 0:v:0 -map 0:a:0? -c copy -movflags +faststart %s"
	// The clip's first video packet and its duration.
	clipProbeArgs = "-v error -select_streams v:0 -read_intervals %+#1 -show_entries packet=pts_time,flags:format=duration -of json %s"
)

// errNoVideo means the media has no video stream, so there is nothing to cut on.
var errNoVideo = errors.New("no video stream")

// clipSegments reports whether window, segment and content-type requests send
// their own clip: [segmentation] clip_segments, true unless set to false.
func clipSegments(s cloud.Segmentation) bool {
	return s.ClipSegments == nil || *s.ClipSegments
}

// useClip points req at its own clip of the media span [startMs, endMs), named
// name. If the clip can't be made, req keeps the whole media file and its
// offsets (the previous behaviour), so the request still runs, only slower.
func useClip(genaiRunConfig *common.GenaiRunConfig, req *common.GenerateContentConfig, name string, startMs, endMs int64) {
	if !clipSegments(genaiRunConfig.CloudConfig.Segmentation) {
		return
	}
	c, err := makeClip(&genaiRunConfig.BasicRunConfig, name, startMs, endMs)
	if err != nil {
		log.Printf("Warning: no clip for %s (%d-%d ms), sending offsets into the whole file: %v", name, startMs, endMs, err)
		return
	}
	req.FileURI = c.URI
	req.StartOffsetMs, req.EndOffsetMs = c.offsetsMs(startMs, endMs)
}

// clip is a span of the analyzed media cut out as its own file.
type clip struct {
	URI            string // gs:// URI of the clip
	OriginMicros   int64  // media time at clip time 0: the keyframe at or before the span start
	DurationMicros int64  // length of the clip
}

// offsetsMs returns the clipping interval inside the clip for the media span
// [startMs, endMs): the same media times measured from the clip's origin,
// rounded to milliseconds. The start is never before the clip, and an end past
// the clip (a span that runs to the end of the media) becomes the clip's end.
func (c clip) offsetsMs(startMs, endMs int64) (int64, int64) {
	start := microsToMs(startMs*1000 - c.OriginMicros)
	end := microsToMs(endMs*1000 - c.OriginMicros)
	if start < 0 {
		start = 0
	}
	if last := c.DurationMicros / 1000; end > last {
		end = last
	}
	return start, end
}

// covers checks that the clip holds the media span [startMs, endMs): it starts
// at or before the span (within keyframeSlackMs) and has time left after the
// span start. The clip may end before endMs only at the end of the media.
func (c clip) covers(startMs, endMs int64) error {
	if c.OriginMicros > (startMs+keyframeSlackMs)*1000 {
		return fmt.Errorf("clip starts at %d µs, after the span start %d ms", c.OriginMicros, startMs)
	}
	if start, end := c.offsetsMs(startMs, endMs); end <= start {
		return fmt.Errorf("clip of %d µs from %d µs doesn't reach the span %d-%d ms", c.DurationMicros, c.OriginMicros, startMs, endMs)
	}
	return nil
}

func microsToMs(us int64) int64 {
	return int64(math.Round(float64(us) / 1000))
}

// formatMicros renders a non-negative time in microseconds as seconds for ffmpeg.
func formatMicros(us int64) string {
	return fmt.Sprintf("%d.%06d", us/1_000_000, us%1_000_000)
}

// keyframeTime is a keyframe's presentation time, pts × num/den seconds.
type keyframeTime struct {
	pts, num, den int64
}

// micros returns the time in microseconds, rounded up, so that seeking to it
// lands on this keyframe and never on the one before.
func (k keyframeTime) micros() int64 {
	n := k.pts * k.num * 1_000_000
	q := n / k.den // truncates toward zero: the ceiling for negative n
	if n%k.den > 0 {
		q++
	}
	return q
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

// cutClip copies the media span [startMs, endMs) of src into dst without
// re-encoding, starting on the keyframe at or before startMs, and returns the
// clip with its origin and duration (URI unset). Both paths are local; src is
// usually on the GCS mount.
func cutClip(src, dst string, startMs, endMs int64) (clip, error) {
	interval := formatMicros((startMs+keyframeSlackMs)*1000) + "%+#1"
	out, se, err := runFF(ffprobePath(), keyframeProbeArgs, interval, src)
	if err != nil {
		return clip{}, fmt.Errorf("find keyframe: %w: %s", err, tail(se, maxStoredErrorBytes))
	}
	kf, err := parseKeyframeProbe(out)
	if err != nil {
		return clip{}, err
	}
	c := clip{OriginMicros: max(kf.micros(), 0)}
	length := (endMs+clipTailMs)*1000 - c.OriginMicros
	if _, se, err := runFF(ffmpegPath(), clipCutArgs, formatMicros(c.OriginMicros), src, formatMicros(length), dst); err != nil {
		return clip{}, fmt.Errorf("cut: %w: %s", err, tail(se, maxStoredErrorBytes))
	}
	out, se, err = runFF(ffprobePath(), clipProbeArgs, dst)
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

// cutClipToTemp cuts the span into a new local temporary file. The caller
// removes the file; on error there is no file left.
func cutClipToTemp(src string, startMs, endMs int64) (string, clip, error) {
	tmp, err := os.CreateTemp("", "clip-*.mp4")
	if err != nil {
		return "", clip{}, err
	}
	path := tmp.Name()
	tmp.Close()
	c, err := cutClip(src, path, startMs, endMs)
	if err != nil {
		os.Remove(path)
		return "", clip{}, err
	}
	return path, c, nil
}

// clipPrefix is the object prefix of the analyzed media's clips. It ends with a
// slash, so it never matches another file's clips.
func clipPrefix(cfg *common.BasicRunConfig) string {
	return common.DerivedPrefix + "clips/" + cfg.InputFile + "/"
}

// clipObject is the object name of the clip called name.
func clipObject(cfg *common.BasicRunConfig, name string) string {
	return clipPrefix(cfg) + name + ".mp4"
}

// makeClip cuts the media span [startMs, endMs) into the clip called name and
// stores it next to the media.
func makeClip(cfg *common.BasicRunConfig, name string, startMs, endMs int64) (clip, error) {
	src, err := inputPath(cfg)
	if err != nil {
		return clip{}, err
	}
	local, c, err := cutClipToTemp(src, startMs, endMs)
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
	w := cfg.GetStorageClient().Bucket(cfg.InputBucket).Object(object).NewWriter(cfg.Ctx)
	w.ContentType = contentType
	if _, err := io.Copy(w, f); err != nil {
		w.Close()
		return err
	}
	return w.Close()
}

// delete_clips removes the analyzed media's clips when the job ends. A failure
// is only logged: the results are saved by then, and leftover clips can be
// removed with scripts/cleanup_media_file.sh or a lifecycle rule (README).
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
		log.Printf("Deleted %d clips under %s", n, prefix)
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
