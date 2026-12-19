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

// isValidMediaId reports whether id is a well-formed media identifier.
// Media IDs are UUIDs generated in model.NewMedia; rejecting anything else
// at the edge is defense in depth on top of parameterized BigQuery queries.
func isValidMediaId(id string) bool {
	_, err := uuid.Parse(id)
	return err == nil
}

func MediaRouter(r *gin.RouterGroup) {
	media := r.Group("/media")
	{
		media.GET("", func(c *gin.Context) {
			query := c.Query("s")
			count, err := strconv.Atoi(c.DefaultQuery("count", "5"))
			if err != nil {
				count = 5
			}
			if len(query) == 0 {
				c.Status(404)
				return
			}
			segmentResults, err := state.searchService.FindSegments(c, query, count)

			if err != nil {
				c.Status(404)
				log.Println(err)
				return
			}

			results, err := assembleSearchMedia(c, segmentResults, state.mediaService.Get, state.mediaService.GetSegment)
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
			out, err := state.mediaService.Get(c, id)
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
			out, err := state.mediaService.GetSegment(c, id, segmentId)
			if err != nil {
				c.Status(404)
				return
			}
			c.JSON(200, out)
		})
	}
}

// assembleSearchMedia groups ranked segment matches by media ID in first-seen
// rank order, reusing segments already loaded by getMedia (so Shots, StartMs,
// EndMs, and BoundarySource are preserved without an extra BigQuery round-trip)
// and falling back to getSegment only when a segment is absent.
func assembleSearchMedia(
	ctx context.Context,
	segmentResults []*model.SegmentMatchResult,
	getMedia func(context.Context, string) (*model.Media, error),
	getSegment func(context.Context, string, int) (*model.Segment, error),
) ([]*model.Media, error) {
	out := make(map[string]*model.Media, len(segmentResults))
	segIndex := make(map[string]map[int]*model.Segment, len(segmentResults))
	order := make([]string, 0, len(segmentResults))

	for _, r := range segmentResults {
		med, ok := out[r.MediaId]
		if !ok {
			m, err := getMedia(ctx, r.MediaId)
			if err != nil {
				return nil, err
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
				return nil, err
			}
		} else {
			copied := *s
			s = &copied
		}

		if len(r.MatchedShots) > 0 {
			s.MatchedShots = enrichMatchedShots(r.MatchedShots, s.Shots)
		}
		med.Segments = append(med.Segments, s)
	}

	results := make([]*model.Media, 0, len(order))
	for _, id := range order {
		results = append(results, out[id])
	}
	return results, nil
}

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
		cp := *ms
		if len(ms.Matches) > 0 {
			cp.Matches = append([]model.ShotListMatch(nil), ms.Matches...)
		}
		if sh, ok := byIdx[ms.ShotIndex]; ok {
			cp.StartMs = sh.StartMs
			cp.EndMs = sh.EndMs
		}
		enriched = append(enriched, &cp)
	}
	return enriched
}
