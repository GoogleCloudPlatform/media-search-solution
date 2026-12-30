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

package services

// Query templates. The only fmt verb permitted inside a quoted/compared
// position is the server-controlled, backtick-quoted table FQN (and the
// numeric top_k / server-generated float literals in QrySequenceKnn).
// All user-influenced values MUST be bound as named query parameters
// (@name) via bigquery.QueryParameter — never interpolated with fmt.
const (
	// QrySequenceKnn restricts the search base table to rows produced by the
	// same embedding model (@model_name) with the same number of dimensions
	// (@dims) as the query vector. Vectors from different models or
	// dimensionalities are not comparable, and a table can contain rows from
	// more than one model or output_dimensionality after an upgrade.
	QrySequenceKnn = "SELECT base.media_id, base.sequence_number FROM VECTOR_SEARCH((SELECT * FROM `%s` WHERE model_name = @model_name AND ARRAY_LENGTH(embeddings) = @dims), 'embeddings', (SELECT [ %s ] as embed), top_k => %d, distance_type => 'EUCLIDEAN') ORDER BY distance asc"
	// QryShotKnn searches shot embeddings restricted to @model_name, @dims, and
	// @kinds (e.g. ["text"] or visual kinds).
	QryShotKnn       = "SELECT base.media_id, base.sequence_number, base.shot_index, base.kind FROM VECTOR_SEARCH((SELECT * FROM `%s` WHERE model_name = @model_name AND ARRAY_LENGTH(embeddings) = @dims AND kind IN UNNEST(@kinds)), 'embeddings', (SELECT [ %s ] as embed), top_k => %d, distance_type => 'EUCLIDEAN') ORDER BY distance asc"
	QryFindMediaById = "SELECT * FROM `%s` WHERE id = @id"
	QryGetSegment    = "SELECT sequence, start, `end`, script, shots FROM `%s`, UNNEST(segments) as s WHERE id = @id AND s.sequence = @sequence"
)
