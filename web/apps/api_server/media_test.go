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
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/media-search-solution/pkg/model"
	"github.com/gin-gonic/gin"
)

func TestAssembleSearchMediaCompactSegmentsOrphansAndMatchedShots(t *testing.T) {
	// Include enough distinct media IDs to catch random Go map iteration order.
	wantOrder := []string{"m-9", "m-2", "m-7", "m-1", "m-5", "m-3", "m-8", "m-4", "m-6", "m-0"}
	matches := make([]*model.SegmentMatchResult, 0, len(wantOrder)+3)
	// Insert an orphaned media ID twice (should be skipped after one lookup, never failing the search).
	matches = append(matches,
		&model.SegmentMatchResult{MediaId: "m-orphan", SequenceNumber: 1},
		&model.SegmentMatchResult{MediaId: "m-orphan", SequenceNumber: 2},
	)
	for _, id := range wantOrder {
		matches = append(matches, &model.SegmentMatchResult{MediaId: id, SequenceNumber: 1})
	}
	// Attach matched shots including one valid shot at 0 ms, one valid shot at 4000 ms,
	// and one missing ShotIndex (99) which must be dropped rather than emitted as 0..0 ms.
	matches[2].MatchedShots = []*model.MatchedShot{
		{ShotIndex: 1, Matches: []model.ShotListMatch{{List: "shot_text", Rank: 1}}},
		{ShotIndex: 99, Matches: []model.ShotListMatch{{List: "shot_visual", Rank: 1}}},
		{ShotIndex: 2, Matches: []model.ShotListMatch{{List: "shot_visual", Rank: 2}}},
	}
	// Add a fallback segment lookup for m-9/99.
	matches = append(matches, &model.SegmentMatchResult{MediaId: "m-9", SequenceNumber: 99})

	var getMediaCalls, orphanCalls, getSegmentCalls int
	getMedia := func(_ context.Context, id string) (*model.Media, error) {
		if id == "m-orphan" {
			orphanCalls++
			return nil, errors.New("not found")
		}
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
				Transcript:     "Full spoken transcript omitted from search",
				Shots: []*model.Shot{
					{Index: 1, StartMs: 0, EndMs: 4000, Description: "Opening shot", InferredNames: []string{"Secret"}},
					{Index: 2, StartMs: 4000, EndMs: 10000, Description: "Closing shot"},
				},
			}},
		}, nil
	}
	getSegment := func(_ context.Context, id string, seq int) (*model.Segment, error) {
		getSegmentCalls++
		return &model.Segment{SequenceNumber: seq, Start: "00:01:00", End: "00:01:10", Script: fmt.Sprintf("fallback %s/%d", id, seq)}, nil
	}

	got, err := assembleSearchMedia(context.Background(), matches, getMedia, getSegment)
	if err != nil {
		t.Fatalf("assembleSearchMedia error: %v", err)
	}
	if orphanCalls != 1 {
		t.Errorf("orphanCalls = %d, want 1 (cached skip for repeated orphan ID)", orphanCalls)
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
	if seg.Shots != nil || seg.Transcript != "" || seg.BoundarySource != "" {
		t.Errorf("search segment must be compact (no shots/transcript/boundary_source): %+v", seg)
	}
	if len(seg.MatchedShots) != 2 {
		t.Fatalf("len(MatchedShots) = %d, want 2 (missing shot 99 dropped)", len(seg.MatchedShots))
	}
	if seg.MatchedShots[0].ShotIndex != 1 || seg.MatchedShots[0].StartMs != 0 || seg.MatchedShots[0].EndMs != 4000 {
		t.Errorf("shot 1 = %+v, want index 1 (0..4000)", seg.MatchedShots[0])
	}
	if seg.MatchedShots[1].ShotIndex != 2 || seg.MatchedShots[1].StartMs != 4000 || seg.MatchedShots[1].EndMs != 10000 {
		t.Errorf("shot 2 = %+v, want index 2 (4000..10000)", seg.MatchedShots[1])
	}

	// Verify JSON shape: compact segments omit shots/transcript/inferred_names,
	// matched_shots preserves start_ms=0, and omits matched_shots when empty.
	raw, err := json.Marshal(got[:2])
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	if strings.Contains(string(raw), `"shots"`) || strings.Contains(string(raw), `"transcript"`) || strings.Contains(string(raw), `"Secret"`) {
		t.Errorf("search JSON leaked full shots/transcript/inferred_names: %s", string(raw))
	}
	var decoded []map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	firstSeg := decoded[0]["segments"].([]any)[0].(map[string]any)
	ms0 := firstSeg["matched_shots"].([]any)[0].(map[string]any)
	if _, ok := ms0["start_ms"]; !ok || ms0["start_ms"].(float64) != 0 {
		t.Errorf("expected start_ms=0 in JSON matched_shots[0], got %s", string(raw))
	}
	secondSeg := decoded[1]["segments"].([]any)[0].(map[string]any)
	if _, exists := secondSeg["matched_shots"]; exists {
		t.Errorf("expected matched_shots omitted when empty, got %s", string(raw))
	}
}

func TestMediaRouterSearchCountValidation(t *testing.T) {
	gin.SetMode(gin.TestMode)
	var gotCount int
	r := gin.New()
	api := r.Group("/api/v1")
	registerMediaRoutes(api, mediaRouterDeps{
		findSegments: func(_ context.Context, _ string, count int) ([]*model.SegmentMatchResult, error) {
			gotCount = count
			return []*model.SegmentMatchResult{}, nil
		},
		getMedia:   func(context.Context, string) (*model.Media, error) { return nil, nil },
		getSegment: func(context.Context, string, int) (*model.Segment, error) { return nil, nil },
	})

	tests := []struct {
		url        string
		wantStatus int
		wantCount  int
	}{
		{"/api/v1/media", http.StatusNotFound, 0},
		{"/api/v1/media?s=chimp", http.StatusOK, 10},
		{"/api/v1/media?s=chimp&count=abc", http.StatusBadRequest, 0},
		{"/api/v1/media?s=chimp&count=0", http.StatusOK, 1},
		{"/api/v1/media?s=chimp&count=-5", http.StatusOK, 1},
		{"/api/v1/media?s=chimp&count=25", http.StatusOK, 25},
		{"/api/v1/media?s=chimp&count=500", http.StatusOK, 100},
	}
	for _, tc := range tests {
		gotCount = 0
		req := httptest.NewRequest(http.MethodGet, tc.url, nil)
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		if rec.Code != tc.wantStatus {
			t.Errorf("GET %s status = %d, want %d", tc.url, rec.Code, tc.wantStatus)
		}
		if tc.wantStatus == http.StatusOK && gotCount != tc.wantCount {
			t.Errorf("GET %s passed count=%d, want %d", tc.url, gotCount, tc.wantCount)
		}
	}
}
