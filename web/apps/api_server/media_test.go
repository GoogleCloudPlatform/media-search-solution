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

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/media-search-solution/pkg/model"
)

func TestAssembleSearchMediaPreservesOrderAndEnrichesMatchedShots(t *testing.T) {
	// Include enough distinct media IDs to catch random Go map iteration order.
	wantOrder := []string{"m-9", "m-2", "m-7", "m-1", "m-5", "m-3", "m-8", "m-4", "m-6", "m-0"}
	matches := make([]*model.SegmentMatchResult, 0, len(wantOrder)+1)
	for _, id := range wantOrder {
		matches = append(matches, &model.SegmentMatchResult{MediaId: id, SequenceNumber: 1})
	}
	// Attach matched shots to the first result and add a second (missing-from-cache) segment for m-9.
	matches[0].MatchedShots = []*model.MatchedShot{
		{ShotIndex: 1, Matches: []model.ShotListMatch{{List: "shot_text", Rank: 1}}},
		{ShotIndex: 2, Matches: []model.ShotListMatch{{List: "shot_visual", Rank: 2}}},
	}
	matches = append(matches, &model.SegmentMatchResult{MediaId: "m-9", SequenceNumber: 99})

	var getMediaCalls, getSegmentCalls int
	getMedia := func(_ context.Context, id string) (*model.Media, error) {
		getMediaCalls++
		return &model.Media{
			Id:    id,
			Title: "Title " + id,
			Segments: []*model.Segment{{
				SequenceNumber: 1,
				Start:          "00:00:00",
				End:            "00:00:10",
				StartMs:        0,
				EndMs:          10000,
				BoundarySource: "cut",
				Script:         "Segment script",
				Shots: []*model.Shot{
					{Index: 1, StartMs: 0, EndMs: 4000, Description: "Opening shot"},
					{Index: 2, StartMs: 4000, EndMs: 10000, Description: "Closing shot"},
				},
			}},
		}, nil
	}
	getSegment := func(_ context.Context, id string, seq int) (*model.Segment, error) {
		getSegmentCalls++
		return &model.Segment{SequenceNumber: seq, Script: fmt.Sprintf("fallback %s/%d", id, seq)}, nil
	}

	got, err := assembleSearchMedia(context.Background(), matches, getMedia, getSegment)
	if err != nil {
		t.Fatalf("assembleSearchMedia error: %v", err)
	}
	if getMediaCalls != len(wantOrder) {
		t.Errorf("getMediaCalls = %d, want %d", getMediaCalls, len(wantOrder))
	}
	if getSegmentCalls != 1 {
		t.Errorf("getSegmentCalls = %d, want 1 (only fallback for m-9/99)", getSegmentCalls)
	}
	if len(got) != len(wantOrder) {
		t.Fatalf("len(got) = %d, want %d", len(got), len(wantOrder))
	}
	for i, wantID := range wantOrder {
		if got[i].Id != wantID {
			t.Errorf("result[%d].Id = %q, want %q", i, got[i].Id, wantID)
		}
	}

	seg := got[0].Segments[0]
	if seg.EndMs != 10000 || seg.BoundarySource != "cut" || len(seg.Shots) != 2 {
		t.Errorf("reused segment missing fields: %+v", seg)
	}
	if len(seg.MatchedShots) != 2 {
		t.Fatalf("len(MatchedShots) = %d, want 2", len(seg.MatchedShots))
	}
	if seg.MatchedShots[0].StartMs != 0 || seg.MatchedShots[0].EndMs != 4000 {
		t.Errorf("shot 1 times = (%d, %d), want (0, 4000)", seg.MatchedShots[0].StartMs, seg.MatchedShots[0].EndMs)
	}
	if seg.MatchedShots[1].StartMs != 4000 || seg.MatchedShots[1].EndMs != 10000 {
		t.Errorf("shot 2 times = (%d, %d), want (4000, 10000)", seg.MatchedShots[1].StartMs, seg.MatchedShots[1].EndMs)
	}

	// Verify JSON shape: array of media, matched_shots includes start_ms=0 when present,
	// and omits matched_shots when empty.
	raw, err := json.Marshal(got[:2])
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	var decoded []map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	firstSegs := decoded[0]["segments"].([]any)
	firstSeg := firstSegs[0].(map[string]any)
	msList := firstSeg["matched_shots"].([]any)
	ms0 := msList[0].(map[string]any)
	if _, ok := ms0["start_ms"]; !ok || ms0["start_ms"].(float64) != 0 {
		t.Errorf("expected start_ms=0 in JSON matched_shots[0], got %s", string(raw))
	}
	secondSegs := decoded[1]["segments"].([]any)
	secondSeg := secondSegs[0].(map[string]any)
	if _, exists := secondSeg["matched_shots"]; exists {
		t.Errorf("expected matched_shots omitted when empty, got %s", string(raw))
	}
	if !strings.Contains(string(raw), `"boundary_source":"cut"`) {
		t.Errorf("expected boundary_source in JSON output, got %s", string(raw))
	}
}
