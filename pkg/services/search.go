// Copyright 2024 Google, LLC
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
//
// Author: rrmcguinness (Ryan McGuinness)
//         jaycherian (Jay Cherian)

package services

import (
	"context"
	"fmt"
	"log"
	"math"
	"sort"
	"strconv"
	"strings"
	"sync"

	"cloud.google.com/go/bigquery"
	"github.com/GoogleCloudPlatform/media-search-solution/pkg/model"
	"google.golang.org/api/iterator"
	"google.golang.org/genai"
)

const (
	rrfK                 = 60
	minRRFCandidateK     = 50
	searchListShotText   = "shot_text"
	searchListShotVisual = "shot_visual"
)

type SearchService struct {
	BigqueryClient *bigquery.Client
	EmbeddingModel *genai.Models
	ModelName      string
	// EmbedConfig must match the config used when the segment embeddings were
	// generated (same OutputDimensionality); nil means model default.
	EmbedConfig        *genai.EmbedContentConfig
	DatasetName        string
	MediaTable         string
	EmbeddingTable     string
	ShotEmbeddingTable string
}

type shotMatchHit struct {
	MediaId        string `bigquery:"media_id"`
	SequenceNumber int    `bigquery:"sequence_number"`
	ShotIndex      int    `bigquery:"shot_index"`
	Kind           string `bigquery:"kind"`
}

func (s *SearchService) FindSegments(ctx context.Context, query string, maxResults int) (out []*model.SegmentMatchResult, err error) {
	out = make([]*model.SegmentMatchResult, 0)

	// Create contents from query
	contents := []*genai.Content{
		genai.NewContentFromText(query, genai.RoleUser),
	}
	searchEmbeddings, err := s.EmbeddingModel.EmbedContent(ctx, s.ModelName, contents, s.EmbedConfig)
	if err != nil {
		return out, fmt.Errorf("failed to embed search query: %w", err)
	}
	if searchEmbeddings == nil || len(searchEmbeddings.Embeddings) == 0 || searchEmbeddings.Embeddings[0] == nil {
		return out, fmt.Errorf("embedding model %s returned no embeddings for search query", s.ModelName)
	}

	return s.findSegmentsByVector(ctx, searchEmbeddings.Embeddings[0].Values, maxResults)
}

func (s *SearchService) findSegmentsByVector(ctx context.Context, values []float32, maxResults int) ([]*model.SegmentMatchResult, error) {
	stringArray := make([]string, len(values))
	for i, f := range values {
		stringArray[i] = strconv.FormatFloat(float64(f), 'f', -1, 64)
	}
	vectorLiteral := strings.Join(stringArray, ",")
	dims := len(stringArray)

	if s.ShotEmbeddingTable == "" {
		return s.querySegments(ctx, vectorLiteral, dims, maxResults)
	}

	candidateK := max(minRRFCandidateK, maxResults*5)
	qctx, cancel := context.WithCancel(ctx)
	defer cancel()

	var (
		segHits        []*model.SegmentMatchResult
		shotTextHits   []shotMatchHit
		shotVisualHits []shotMatchHit
		segErr         error
		shotTextErr    error
		shotVisualErr  error
		wg             sync.WaitGroup
	)

	wg.Add(3)
	go func() {
		defer wg.Done()
		hits, err := s.querySegments(qctx, vectorLiteral, dims, candidateK)
		if err != nil {
			segErr = fmt.Errorf("segment_text search: %w", err)
			cancel()
			return
		}
		segHits = hits
	}()
	go func() {
		defer wg.Done()
		hits, err := s.queryShots(qctx, vectorLiteral, dims, candidateK, []string{model.ShotEmbeddingKindText})
		if err != nil {
			shotTextErr = err
			return
		}
		shotTextHits = hits
	}()
	go func() {
		defer wg.Done()
		hits, err := s.queryShots(qctx, vectorLiteral, dims, candidateK, model.VisualShotEmbeddingKinds())
		if err != nil {
			shotVisualErr = err
			return
		}
		shotVisualHits = hits
	}()
	wg.Wait()

	if segErr != nil {
		return make([]*model.SegmentMatchResult, 0), segErr
	}
	if shotTextErr != nil {
		log.Printf("Warning: shot_text search failed (%v); degrading without shot_text results", shotTextErr)
	}
	if shotVisualErr != nil {
		log.Printf("Warning: shot_visual search failed (%v); degrading without shot_visual results", shotVisualErr)
	}
	return fuseSearchResults(segHits, shotTextHits, shotVisualHits, maxResults, rrfK), nil
}

func (s *SearchService) tableFQN(table string) string {
	return strings.Replace(s.BigqueryClient.Dataset(s.DatasetName).Table(table).FullyQualifiedName(), ":", ".", -1)
}

func (s *SearchService) querySegments(ctx context.Context, vectorLiteral string, dims, topK int) ([]*model.SegmentMatchResult, error) {
	out := make([]*model.SegmentMatchResult, 0)
	queryText := fmt.Sprintf(QrySequenceKnn, s.tableFQN(s.EmbeddingTable), vectorLiteral, topK)
	q := s.BigqueryClient.Query(queryText)
	q.Parameters = []bigquery.QueryParameter{
		{Name: "model_name", Value: s.ModelName},
		{Name: "dims", Value: dims},
	}
	itr, err := q.Read(ctx)
	if err != nil {
		return out, err
	}
	for {
		r := &model.SegmentMatchResult{}
		err := itr.Next(r)
		if err == iterator.Done {
			break
		}
		if err != nil {
			return out, fmt.Errorf("reading vector search results: %w", err)
		}
		out = append(out, r)
	}
	return out, nil
}

func (s *SearchService) queryShots(ctx context.Context, vectorLiteral string, dims, topK int, kinds []string) ([]shotMatchHit, error) {
	out := make([]shotMatchHit, 0)
	queryText := fmt.Sprintf(QryShotKnn, s.tableFQN(s.ShotEmbeddingTable), vectorLiteral, topK)
	q := s.BigqueryClient.Query(queryText)
	q.Parameters = []bigquery.QueryParameter{
		{Name: "model_name", Value: s.ModelName},
		{Name: "dims", Value: dims},
		{Name: "kinds", Value: kinds},
	}
	itr, err := q.Read(ctx)
	if err != nil {
		return out, err
	}
	for {
		var h shotMatchHit
		err := itr.Next(&h)
		if err == iterator.Done {
			break
		}
		if err != nil {
			return out, fmt.Errorf("reading shot vector search results: %w", err)
		}
		out = append(out, h)
	}
	return out, nil
}

type segKey struct {
	mediaID string
	seq     int
}

type shotKey struct {
	mediaID string
	seq     int
	shotIdx int
}

func dedupeShotHits(hits []shotMatchHit) []shotMatchHit {
	seen := make(map[shotKey]struct{}, len(hits))
	out := make([]shotMatchHit, 0, len(hits))
	for _, h := range hits {
		k := shotKey{mediaID: h.MediaId, seq: h.SequenceNumber, shotIdx: h.ShotIndex}
		if _, ok := seen[k]; ok {
			continue
		}
		seen[k] = struct{}{}
		out = append(out, h)
	}
	return out
}

func rrfScore(ranks []int, k int) float64 {
	sorted := append([]int(nil), ranks...)
	sort.Ints(sorted)
	var score float64
	for _, r := range sorted {
		score += 1.0 / float64(k+r)
	}
	return score
}

// fuseSearchResults combines ranked segment_text, shot_text, and shot_visual
// lists using reciprocal rank fusion (RRF). Shot hits are deduplicated per
// (media_id, sequence_number, shot_index) and re-ranked consecutively from 1 so
// multiple matching frames from the same shot do not penalize subsequent shots.
func fuseSearchResults(segHits []*model.SegmentMatchResult, shotTextHits, shotVisualHits []shotMatchHit, maxResults, k int) []*model.SegmentMatchResult {
	if maxResults <= 0 {
		return make([]*model.SegmentMatchResult, 0)
	}
	if k <= 0 {
		k = rrfK
	}

	type shotAcc struct {
		shotIndex int
		bestRank  int
		matches   []model.ShotListMatch
	}
	type segAcc struct {
		key       segKey
		listRanks []int
		bestRank  int
		shots     map[int]*shotAcc
	}

	segs := make(map[segKey]*segAcc)
	getSeg := func(key segKey) *segAcc {
		if acc, ok := segs[key]; ok {
			return acc
		}
		acc := &segAcc{key: key, bestRank: math.MaxInt}
		segs[key] = acc
		return acc
	}
	recordListRank := func(acc *segAcc, rank int) {
		acc.listRanks = append(acc.listRanks, rank)
		if rank < acc.bestRank {
			acc.bestRank = rank
		}
	}

	seenSeg := make(map[segKey]struct{}, len(segHits))
	segRank := 0
	for _, h := range segHits {
		if h == nil {
			continue
		}
		key := segKey{mediaID: h.MediaId, seq: h.SequenceNumber}
		if _, ok := seenSeg[key]; ok {
			continue
		}
		seenSeg[key] = struct{}{}
		segRank++
		recordListRank(getSeg(key), segRank)
	}

	addShotList := func(listName string, hits []shotMatchHit) {
		deduped := dedupeShotHits(hits)
		seenSegInList := make(map[segKey]struct{}, len(deduped))
		for i, h := range deduped {
			rank := i + 1
			key := segKey{mediaID: h.MediaId, seq: h.SequenceNumber}
			acc := getSeg(key)
			if _, ok := seenSegInList[key]; !ok {
				seenSegInList[key] = struct{}{}
				recordListRank(acc, rank)
			}
			if acc.shots == nil {
				acc.shots = make(map[int]*shotAcc)
			}
			sa, ok := acc.shots[h.ShotIndex]
			if !ok {
				sa = &shotAcc{shotIndex: h.ShotIndex, bestRank: rank}
				acc.shots[h.ShotIndex] = sa
			} else if rank < sa.bestRank {
				sa.bestRank = rank
			}
			sa.matches = append(sa.matches, model.ShotListMatch{List: listName, Rank: rank})
		}
	}

	addShotList(searchListShotText, shotTextHits)
	addShotList(searchListShotVisual, shotVisualHits)

	type scoredSeg struct {
		acc   *segAcc
		score float64
	}
	ranked := make([]scoredSeg, 0, len(segs))
	for _, acc := range segs {
		ranked = append(ranked, scoredSeg{acc: acc, score: rrfScore(acc.listRanks, k)})
	}
	sort.Slice(ranked, func(i, j int) bool {
		if ranked[i].score != ranked[j].score {
			return ranked[i].score > ranked[j].score
		}
		if ranked[i].acc.bestRank != ranked[j].acc.bestRank {
			return ranked[i].acc.bestRank < ranked[j].acc.bestRank
		}
		if ranked[i].acc.key.mediaID != ranked[j].acc.key.mediaID {
			return ranked[i].acc.key.mediaID < ranked[j].acc.key.mediaID
		}
		return ranked[i].acc.key.seq < ranked[j].acc.key.seq
	})

	if len(ranked) > maxResults {
		ranked = ranked[:maxResults]
	}

	out := make([]*model.SegmentMatchResult, 0, len(ranked))
	for _, item := range ranked {
		res := &model.SegmentMatchResult{
			MediaId:        item.acc.key.mediaID,
			SequenceNumber: item.acc.key.seq,
		}
		if len(item.acc.shots) > 0 {
			shotList := make([]*shotAcc, 0, len(item.acc.shots))
			for _, sa := range item.acc.shots {
				sort.Slice(sa.matches, func(i, j int) bool {
					if sa.matches[i].Rank != sa.matches[j].Rank {
						return sa.matches[i].Rank < sa.matches[j].Rank
					}
					return sa.matches[i].List < sa.matches[j].List
				})
				shotList = append(shotList, sa)
			}
			sort.Slice(shotList, func(i, j int) bool {
				if shotList[i].bestRank != shotList[j].bestRank {
					return shotList[i].bestRank < shotList[j].bestRank
				}
				return shotList[i].shotIndex < shotList[j].shotIndex
			})
			res.MatchedShots = make([]*model.MatchedShot, len(shotList))
			for i, sa := range shotList {
				res.MatchedShots[i] = &model.MatchedShot{
					ShotIndex: sa.shotIndex,
					Matches:   sa.matches,
				}
			}
		}
		out = append(out, res)
	}
	return out
}
