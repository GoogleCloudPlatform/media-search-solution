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

package services

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"

	"cloud.google.com/go/bigquery"
	"github.com/GoogleCloudPlatform/media-search-solution/pkg/model"
	"google.golang.org/api/option"
)

func TestFuseSearchResults(t *testing.T) {
	t.Run("collapses shots to unique segments per list (best shot wins) and combines three lists", func(t *testing.T) {
		segHits := []*model.SegmentMatchResult{
			{MediaId: "m1", SequenceNumber: 1}, // rank 1
			{MediaId: "m2", SequenceNumber: 1}, // rank 2
		}
		shotTextHits := []shotMatchHit{
			{MediaId: "m2", SequenceNumber: 1, ShotIndex: 3, Kind: model.ShotEmbeddingKindText}, // seg rank 1
			{MediaId: "m3", SequenceNumber: 2, ShotIndex: 1, Kind: model.ShotEmbeddingKindText}, // seg rank 2
		}
		// m2/1 appears across multiple frames (shot 3) and another shot (shot 4);
		// collapsing to segments gives m2/1 seg rank 1 (best shot = 3) and m1/1 seg rank 2 (best shot = 2).
		shotVisualHits := []shotMatchHit{
			{MediaId: "m2", SequenceNumber: 1, ShotIndex: 3, Kind: model.ShotEmbeddingKindFrameFirst},
			{MediaId: "m2", SequenceNumber: 1, ShotIndex: 3, Kind: model.ShotEmbeddingKindFrameMiddle},
			{MediaId: "m2", SequenceNumber: 1, ShotIndex: 4, Kind: model.ShotEmbeddingKindFrameLast},
			{MediaId: "m1", SequenceNumber: 1, ShotIndex: 2, Kind: model.ShotEmbeddingKindFrameFirst},
		}

		// Scores (k=60):
		// m2/1: seg 2 (1/62) + shot_text 1 (1/61) + shot_visual 1 (1/61)
		// m1/1: seg 1 (1/61) + shot_visual 2 (1/62)
		// m3/2: shot_text 2 (1/62)
		got := fuseSearchResults(segHits, shotTextHits, shotVisualHits, 10, 60)
		if len(got) != 3 {
			t.Fatalf("len(got) = %d, want 3", len(got))
		}
		if got[0].MediaId != "m2" || got[0].SequenceNumber != 1 {
			t.Errorf("rank 1 = %+v, want m2/1", got[0])
		}
		wantM2Shots := []*model.MatchedShot{
			{
				ShotIndex: 3,
				Matches: []model.ShotListMatch{
					{List: "shot_text", Rank: 1},
					{List: "shot_visual", Rank: 1},
				},
			},
		}
		if !reflect.DeepEqual(got[0].MatchedShots, wantM2Shots) {
			t.Errorf("m2/1 matched_shots = %+v, want %+v", got[0].MatchedShots, wantM2Shots)
		}
		if got[1].MediaId != "m1" || got[1].SequenceNumber != 1 {
			t.Errorf("rank 2 = %+v, want m1/1", got[1])
		}
		wantM1Shots := []*model.MatchedShot{
			{
				ShotIndex: 2,
				Matches:   []model.ShotListMatch{{List: "shot_visual", Rank: 2}},
			},
		}
		if !reflect.DeepEqual(got[1].MatchedShots, wantM1Shots) {
			t.Errorf("m1/1 matched_shots = %+v, want %+v", got[1].MatchedShots, wantM1Shots)
		}
		if got[2].MediaId != "m3" || got[2].SequenceNumber != 2 {
			t.Errorf("rank 3 = %+v, want m3/2", got[2])
		}
	})

	t.Run("many shots from one segment do not push down the next segment", func(t *testing.T) {
		var shotTextHits []shotMatchHit
		for idx := 1; idx <= 20; idx++ {
			shotTextHits = append(shotTextHits, shotMatchHit{
				MediaId: "mLong", SequenceNumber: 1, ShotIndex: idx, Kind: model.ShotEmbeddingKindText,
			})
		}
		shotTextHits = append(shotTextHits, shotMatchHit{
			MediaId: "mNext", SequenceNumber: 1, ShotIndex: 5, Kind: model.ShotEmbeddingKindText,
		})
		shotVisualHits := []shotMatchHit{
			{MediaId: "mX", SequenceNumber: 1, ShotIndex: 1, Kind: model.ShotEmbeddingKindFrameFirst},
			{MediaId: "mY", SequenceNumber: 1, ShotIndex: 1, Kind: model.ShotEmbeddingKindFrameFirst},
			{MediaId: "mOther", SequenceNumber: 1, ShotIndex: 1, Kind: model.ShotEmbeddingKindFrameFirst},
		}
		got := fuseSearchResults(nil, shotTextHits, shotVisualHits, 10, 60)
		// Rank 1: mLong, mX (1/61); Rank 2: mNext, mY (1/62); Rank 3: mOther (1/63).
		// Without segment collapsing, mNext would be pushed to rank 21 (1/81) and lose to mOther!
		wantOrder := []string{"mLong", "mX", "mNext", "mY", "mOther"}
		if len(got) != len(wantOrder) {
			t.Fatalf("len(got) = %d, want %d", len(got), len(wantOrder))
		}
		for i, wantID := range wantOrder {
			if got[i].MediaId != wantID {
				t.Errorf("pos %d = %s, want %s", i, got[i].MediaId, wantID)
			}
		}
		if len(got[0].MatchedShots) != 1 || got[0].MatchedShots[0].ShotIndex != 1 {
			t.Errorf("mLong matched_shots = %+v, want best shot 1 only", got[0].MatchedShots)
		}
		if got[2].MatchedShots[0].ShotIndex != 5 || got[2].MatchedShots[0].Matches[0].Rank != 2 {
			t.Errorf("mNext matched_shots = %+v, want shot 5 at segment rank 2", got[2].MatchedShots)
		}
	})

	t.Run("distinct winning shots from shot_text and shot_visual are both kept as evidence", func(t *testing.T) {
		shotTextHits := []shotMatchHit{
			{MediaId: "m1", SequenceNumber: 1, ShotIndex: 7, Kind: model.ShotEmbeddingKindText},
		}
		shotVisualHits := []shotMatchHit{
			{MediaId: "m2", SequenceNumber: 1, ShotIndex: 1, Kind: model.ShotEmbeddingKindFrameFirst},
			{MediaId: "m1", SequenceNumber: 1, ShotIndex: 4, Kind: model.ShotEmbeddingKindFrameMiddle},
		}
		got := fuseSearchResults(nil, shotTextHits, shotVisualHits, 5, 60)
		wantShots := []*model.MatchedShot{
			{ShotIndex: 7, Matches: []model.ShotListMatch{{List: "shot_text", Rank: 1}}},
			{ShotIndex: 4, Matches: []model.ShotListMatch{{List: "shot_visual", Rank: 2}}},
		}
		if !reflect.DeepEqual(got[0].MatchedShots, wantShots) {
			t.Errorf("m1 matched_shots = %+v, want %+v", got[0].MatchedShots, wantShots)
		}
	})

	t.Run("deterministic tie breaking and maxResults cap", func(t *testing.T) {
		segHits := []*model.SegmentMatchResult{
			{MediaId: "m2", SequenceNumber: 1}, // rank 1
			{MediaId: "m1", SequenceNumber: 2}, // rank 2
			{MediaId: "m1", SequenceNumber: 1}, // rank 3
		}
		shotTextHits := []shotMatchHit{
			{MediaId: "m1", SequenceNumber: 1, ShotIndex: 1, Kind: model.ShotEmbeddingKindText}, // rank 1
			{MediaId: "m1", SequenceNumber: 2, ShotIndex: 1, Kind: model.ShotEmbeddingKindText}, // rank 2
			{MediaId: "m2", SequenceNumber: 1, ShotIndex: 1, Kind: model.ShotEmbeddingKindText}, // rank 3
		}
		got := fuseSearchResults(segHits, shotTextHits, nil, 2, 60)
		if len(got) != 2 || got[0].MediaId != "m1" || got[0].SequenceNumber != 1 || got[1].MediaId != "m2" || got[1].SequenceNumber != 1 {
			t.Errorf("got = %+v, want [m1/1, m2/1]", got)
		}

		// Exact IEEE-754 score tie with different bestRank (k=1):
		// mSolo at rank 1 (1/2 = 0.5, bestRank 1) beats mPair at rank 3 in two lists (1/4 + 1/4 = 0.5, bestRank 3).
		segTie := []*model.SegmentMatchResult{
			{MediaId: "mSolo", SequenceNumber: 1},
			{MediaId: "mPad", SequenceNumber: 1},
			{MediaId: "mPair", SequenceNumber: 1},
		}
		shotTie := []shotMatchHit{
			{MediaId: "mPad", SequenceNumber: 1, ShotIndex: 1},
			{MediaId: "mPad", SequenceNumber: 2, ShotIndex: 1},
			{MediaId: "mPair", SequenceNumber: 1, ShotIndex: 1},
		}
		gotTie := fuseSearchResults(segTie, shotTie, nil, 4, 1)
		if len(gotTie) != 4 || gotTie[1].MediaId != "mSolo" || gotTie[2].MediaId != "mPair" {
			t.Errorf("bestRank tie-break got = [%s, %s, %s, %s], want mSolo before mPair at positions 1,2",
				gotTie[0].MediaId, gotTie[1].MediaId, gotTie[2].MediaId, gotTie[3].MediaId)
		}
	})

	t.Run("empty shot lists leave MatchedShots nil", func(t *testing.T) {
		segHits := []*model.SegmentMatchResult{{MediaId: "m1", SequenceNumber: 1}}
		got := fuseSearchResults(segHits, nil, nil, 5, 60)
		if len(got) != 1 || got[0].MatchedShots != nil {
			t.Errorf("got = %+v, want 1 segment with nil MatchedShots", got)
		}
	})
}

func TestFindSegmentsByVectorBigQueryRouting(t *testing.T) {
	type bqReq struct {
		Query           string `json:"query"`
		QueryParameters []struct {
			Name           string `json:"name"`
			ParameterValue struct {
				Value       string `json:"value"`
				ArrayValues []struct {
					Value string `json:"value"`
				} `json:"arrayValues"`
			} `json:"parameterValue"`
		} `json:"queryParameters"`
	}

	var (
		mu       sync.Mutex
		reqs     []bqReq
		failShot bool
		failSeg  bool
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/queries") {
			http.Error(w, "unexpected request: "+r.Method+" "+r.URL.Path, http.StatusNotFound)
			return
		}
		var body bqReq
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		reqs = append(reqs, body)
		shouldFailShot := failShot && strings.Contains(body.Query, "shot_embeddings")
		shouldFailSeg := failSeg && strings.Contains(body.Query, "segment_embeddings")
		mu.Unlock()
		if shouldFailShot {
			http.Error(w, `{"error":{"code":404,"message":"Not found: Table p:media_ds.shot_embeddings","errors":[{"reason":"notFound"}]}}`, http.StatusNotFound)
			return
		}
		if shouldFailSeg {
			http.Error(w, `{"error":{"code":400,"message":"segment boom","errors":[{"reason":"invalid"}]}}`, http.StatusBadRequest)
			return
		}
		if strings.Contains(body.Query, "shot_embeddings") {
			isText := false
			for _, p := range body.QueryParameters {
				if p.Name == "kinds" && len(p.ParameterValue.ArrayValues) == 1 && p.ParameterValue.ArrayValues[0].Value == "text" {
					isText = true
				}
			}
			if isText {
				_, _ = w.Write([]byte(`{"jobComplete":true,"jobReference":{"projectId":"p","jobId":"jt"},"totalRows":"1","schema":{"fields":[{"name":"media_id","type":"STRING"},{"name":"sequence_number","type":"INTEGER"},{"name":"shot_index","type":"INTEGER"},{"name":"kind","type":"STRING"}]},"rows":[{"f":[{"v":"m1"},{"v":"1"},{"v":"2"},{"v":"text"}]}]}`))
				return
			}
			_, _ = w.Write([]byte(`{"jobComplete":true,"jobReference":{"projectId":"p","jobId":"jv"},"totalRows":"0","schema":{"fields":[{"name":"media_id","type":"STRING"},{"name":"sequence_number","type":"INTEGER"},{"name":"shot_index","type":"INTEGER"},{"name":"kind","type":"STRING"}]},"rows":[]}`))
			return
		}
		_, _ = w.Write([]byte(`{"jobComplete":true,"jobReference":{"projectId":"p","jobId":"js"},"totalRows":"1","schema":{"fields":[{"name":"media_id","type":"STRING"},{"name":"sequence_number","type":"INTEGER"}]},"rows":[{"f":[{"v":"m1"},{"v":"1"}]}]}`))
	}))
	defer srv.Close()

	ctx := context.Background()
	client, err := bigquery.NewClient(ctx, "p",
		option.WithEndpoint(srv.URL),
		option.WithHTTPClient(srv.Client()),
		option.WithoutAuthentication(),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	svc := &SearchService{
		BigqueryClient: client,
		ModelName:      "gemini-embedding-2",
		DatasetName:    "media_ds",
		EmbeddingTable: "segment_embeddings",
	}

	// Non-positive maxResults returns empty without querying BigQuery.
	if got, err := svc.findSegmentsByVector(ctx, []float32{0.5, -0.5}, 0); err != nil || len(got) != 0 || len(reqs) != 0 {
		t.Fatalf("maxResults=0 -> got=%v err=%v reqs=%d, want empty and 0 queries", got, err, len(reqs))
	}

	// Without ShotEmbeddingTable: single query with top_k => 5.
	got, err := svc.findSegmentsByVector(ctx, []float32{0.5, -0.5}, 5)
	if err != nil {
		t.Fatalf("single-list search error: %v", err)
	}
	if len(got) != 1 || got[0].MatchedShots != nil {
		t.Errorf("single-list got = %+v, want 1 segment without MatchedShots", got)
	}
	if len(reqs) != 1 || !strings.Contains(reqs[0].Query, "top_k => 5") {
		t.Errorf("single-list reqs = %+v, want 1 query with top_k => 5", reqs)
	}

	// With ShotEmbeddingTable: segment_text & shot_text get top_k => 50; shot_visual gets 3*50 = 150.
	mu.Lock()
	reqs = nil
	mu.Unlock()
	svc.ShotEmbeddingTable = "shot_embeddings"
	got, err = svc.findSegmentsByVector(ctx, []float32{0.5, -0.5}, 5)
	if err != nil {
		t.Fatalf("RRF search error: %v", err)
	}
	mu.Lock()
	rrfReqs := append([]bqReq(nil), reqs...)
	mu.Unlock()
	if len(rrfReqs) != 3 {
		t.Fatalf("RRF issued %d queries, want 3", len(rrfReqs))
	}
	var sawSeg, sawShotText, sawShotVisual bool
	for _, rq := range rrfReqs {
		if strings.Contains(rq.Query, "segment_embeddings") {
			if !strings.Contains(rq.Query, "top_k => 50") {
				t.Errorf("segment query top_k mismatch: %s", rq.Query)
			}
			sawSeg = true
			continue
		}
		if !strings.Contains(rq.Query, "IN UNNEST(@kinds)") {
			t.Errorf("expected IN UNNEST(@kinds) in shot query: %s", rq.Query)
		}
		for _, p := range rq.QueryParameters {
			if p.Name != "kinds" {
				continue
			}
			var vals []string
			for _, av := range p.ParameterValue.ArrayValues {
				vals = append(vals, av.Value)
			}
			if reflect.DeepEqual(vals, []string{"text"}) {
				if !strings.Contains(rq.Query, "top_k => 50") {
					t.Errorf("shot_text query top_k mismatch: %s", rq.Query)
				}
				sawShotText = true
			} else if reflect.DeepEqual(vals, model.VisualShotEmbeddingKinds()) {
				if !strings.Contains(rq.Query, "top_k => 150") {
					t.Errorf("shot_visual query top_k mismatch (want 3*50=150): %s", rq.Query)
				}
				sawShotVisual = true
			}
		}
	}
	if !sawSeg || !sawShotText || !sawShotVisual {
		t.Errorf("missing expected query list: seg=%v shotText=%v shotVisual=%v", sawSeg, sawShotText, sawShotVisual)
	}
	if len(got) != 1 || len(got[0].MatchedShots) != 1 || got[0].MatchedShots[0].ShotIndex != 2 {
		t.Errorf("RRF got = %+v, want m1/1 with matched shot 2", got)
	}

	// Error from shot_embeddings queries degrades gracefully to segment-only results.
	mu.Lock()
	failShot = true
	mu.Unlock()
	got, err = svc.findSegmentsByVector(ctx, []float32{0.5, -0.5}, 5)
	if err != nil {
		t.Fatalf("expected graceful degradation when shot_embeddings query fails, got error: %v", err)
	}
	if len(got) != 1 || got[0].MediaId != "m1" || got[0].SequenceNumber != 1 || len(got[0].MatchedShots) != 0 {
		t.Errorf("degraded got = %+v, want segment m1/1 without matched shots", got)
	}

	// Error from segment_embeddings query is still propagated.
	mu.Lock()
	failShot = false
	failSeg = true
	mu.Unlock()
	if _, err := svc.findSegmentsByVector(ctx, []float32{0.5, -0.5}, 5); err == nil {
		t.Error("expected error when segment_embeddings query fails, got nil")
	}
}
