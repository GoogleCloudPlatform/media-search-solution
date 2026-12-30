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

package main

import (
	"context"
	"log"
	"strconv"

	"github.com/GoogleCloudPlatform/media-search-solution/pkg/model"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

const (
	defaultSearchCount = 10
	minSearchCount     = 1
	maxSearchCount     = 100
)

type mediaRouterDeps struct {
	findSegments func(context.Context, string, int) ([]*model.SegmentMatchResult, error)
	getMedia     func(context.Context, string) (*model.Media, error)
	getSegment   func(context.Context, string, int) (*model.Segment, error)
}

// isValidMediaId reports whether id is a well-formed media identifier.
// Media IDs are UUIDs generated in model.NewMedia; rejecting anything else
// at the edge is defense in depth on top of parameterized BigQuery queries.
func isValidMediaId(id string) bool {
	_, err := uuid.Parse(id)
	return err == nil
}

// parseSearchCount parses the optional ?count= parameter, defaulting to 10 when
// empty, rejecting non-integers, and clamping valid integers to [1, 100].
func parseSearchCount(raw string) (int, error) {
	if raw == "" {
		return defaultSearchCount, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return 0, err
	}
	return min(max(n, minSearchCount), maxSearchCount), nil
}

func MediaRouter(r *gin.RouterGroup) {
	registerMediaRoutes(r, mediaRouterDeps{
		findSegments: func(ctx context.Context, query string, count int) ([]*model.SegmentMatchResult, error) {
			return state.searchService.FindSegments(ctx, query, count)
		},
		getMedia: func(ctx context.Context, id string) (*model.Media, error) {
			return state.mediaService.Get(ctx, id)
		},
		getSegment: func(ctx context.Context, id string, seq int) (*model.Segment, error) {
			return state.mediaService.GetSegment(ctx, id, seq)
		},
	})
}

func registerMediaRoutes(r *gin.RouterGroup, deps mediaRouterDeps) {
	media := r.Group("/media")
	{
		media.GET("", func(c *gin.Context) {
			query := c.Query("s")
			if len(query) == 0 {
				c.Status(404)
				return
			}
			count, err := parseSearchCount(c.Query("count"))
			if err != nil {
				c.Status(400)
				return
			}
			segmentResults, err := deps.findSegments(c, query, count)
			if err != nil {
				c.Status(404)
				log.Println(err)
				return
			}

			results, err := assembleSearchMedia(c, segmentResults, deps.getMedia, deps.getSegment)
			if err != nil {
				log.Print(err)
				c.Status(400)
				return
			}
			c.JSON(200, results)
		})

		media.GET("/:id", func(c *gin.Context) {
			id := c.Param("id")
			if !isValidMediaId(id) {
				c.Status(400)
				return
			}
			out, err := deps.getMedia(c, id)
			if err != nil {
				c.Status(404)
				return
			}
			c.JSON(200, out)
		})

		media.GET("/:id/segments/:segment_id", func(c *gin.Context) {
			id := c.Param("id")
			if !isValidMediaId(id) {
				c.Status(400)
				return
			}
			segmentId, err := strconv.Atoi(c.Param("segment_id"))
			if err != nil {
				c.Status(400)
				return
			}
			out, err := deps.getSegment(c, id, segmentId)
			if err != nil {
				c.Status(404)
				return
			}
			c.JSON(200, out)
		})
	}
}

// assembleSearchMedia groups ranked segment matches by media ID in first-seen
// rank order, returning compact segments ({sequence, start, end, script,
// matched_shots}) while leaving full shots[] and transcript to GET /media/:id.
// Segments already loaded by getMedia are reused to enrich matched_shots times
// without an extra BigQuery round-trip. Orphaned media or segment IDs are
// logged and skipped rather than failing the search request.
func assembleSearchMedia(
	ctx context.Context,
	segmentResults []*model.SegmentMatchResult,
	getMedia func(context.Context, string) (*model.Media, error),
	getSegment func(context.Context, string, int) (*model.Segment, error),
) ([]*model.Media, error) {
	out := make(map[string]*model.Media, len(segmentResults))
	segIndex := make(map[string]map[int]*model.Segment, len(segmentResults))
	skippedMedia := make(map[string]bool)
	order := make([]string, 0, len(segmentResults))

	for _, r := range segmentResults {
		if r == nil || skippedMedia[r.MediaId] {
			continue
		}
		med, ok := out[r.MediaId]
		if !ok {
			m, err := getMedia(ctx, r.MediaId)
			if err != nil {
				if ctx != nil && ctx.Err() != nil {
					return nil, ctx.Err()
				}
				log.Printf("Warning: search matched missing media %s (%v); skipping", r.MediaId, err)
				skippedMedia[r.MediaId] = true
				continue
			}
			bySeq := make(map[int]*model.Segment, len(m.Segments))
			for _, seg := range m.Segments {
				if seg != nil {
					bySeq[seg.SequenceNumber] = seg
				}
			}
			segIndex[r.MediaId] = bySeq
			m.Segments = make([]*model.Segment, 0)
			out[r.MediaId] = m
			order = append(order, r.MediaId)
			med = m
		}

		s, ok := segIndex[r.MediaId][r.SequenceNumber]
		if !ok {
			var err error
			s, err = getSegment(ctx, r.MediaId, r.SequenceNumber)
			if err != nil {
				if ctx != nil && ctx.Err() != nil {
					return nil, ctx.Err()
				}
				log.Printf("Warning: search matched missing segment %s/%d (%v); skipping", r.MediaId, r.SequenceNumber, err)
				continue
			}
		}

		compact := &model.Segment{
			SequenceNumber: s.SequenceNumber,
			Start:          s.Start,
			End:            s.End,
			Script:         s.Script,
		}
		if len(r.MatchedShots) > 0 {
			compact.MatchedShots = enrichMatchedShots(r.MatchedShots, s.Shots)
		}
		med.Segments = append(med.Segments, compact)
	}

	results := make([]*model.Media, 0, len(order))
	for _, id := range order {
		if len(out[id].Segments) > 0 {
			results = append(results, out[id])
		}
	}
	return results, nil
}

// enrichMatchedShots attaches authoritative StartMs and EndMs from shots to
// each matched shot, dropping any match whose ShotIndex is absent from shots
// rather than reporting bogus 0..0 ms timestamps.
func enrichMatchedShots(matched []*model.MatchedShot, shots []*model.Shot) []*model.MatchedShot {
	byIdx := make(map[int]*model.Shot, len(shots))
	for _, sh := range shots {
		if sh != nil {
			byIdx[sh.Index] = sh
		}
	}
	enriched := make([]*model.MatchedShot, 0, len(matched))
	for _, ms := range matched {
		if ms == nil {
			continue
		}
		sh, ok := byIdx[ms.ShotIndex]
		if !ok {
			continue
		}
		cp := *ms
		if len(ms.Matches) > 0 {
			cp.Matches = append([]model.ShotListMatch(nil), ms.Matches...)
		}
		cp.StartMs = sh.StartMs
		cp.EndMs = sh.EndMs
		enriched = append(enriched, &cp)
	}
	if len(enriched) == 0 {
		return nil
	}
	return enriched
}
