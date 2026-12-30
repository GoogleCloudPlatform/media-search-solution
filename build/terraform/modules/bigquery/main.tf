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
// Author:  rrmcguinness (Ryan McGuinness)

terraform {
  required_version = ">= 0.12"
  required_providers {
    google = {
      source  = "hashicorp/google"
      version = "~> 6.5.0"
    }
  }
}

# TODO for production we may want to add customer managed encryption

# trunk-ignore(checkov/CKV_GCP_81)
resource "google_bigquery_dataset" "media_ds" {
  dataset_id                  = "media_ds"
  description                 = "Media data source for media file object"
  location                    = "US"
  delete_contents_on_destroy = false
  max_time_travel_hours = 96
  labels = {
    env = "test"
  }
}

# trunk-ignore(checkov/CKV_GCP_80)
resource "google_bigquery_table" "media_ds_segment_embeddings" {
  dataset_id = google_bigquery_dataset.media_ds.dataset_id
  table_id   = "segment_embeddings"
  deletion_protection = true
  schema = <<EOF
[
    {
        "name": "media_id",
        "type": "STRING",
        "mode": "REQUIRED"
    },
    {
        "name": "model_name",
        "type": "STRING",
        "mode": "REQUIRED"
    },
    {
        "name": "sequence_number",
        "type": "INTEGER",
        "mode": "REQUIRED"
    },
    {
        "name": "embeddings",
        "type": "FLOAT64",
        "mode": "REPEATED"
    }
]
EOF
}

# trunk-ignore(checkov/CKV_GCP_80)
resource "google_bigquery_table" "media_ds_shot_embeddings" {
  dataset_id = google_bigquery_dataset.media_ds.dataset_id
  table_id   = "shot_embeddings"
  deletion_protection = true
  schema = <<EOF
[
    {
        "name": "media_id",
        "type": "STRING",
        "mode": "REQUIRED"
    },
    {
        "name": "sequence_number",
        "type": "INTEGER",
        "mode": "REQUIRED"
    },
    {
        "name": "shot_index",
        "type": "INTEGER",
        "mode": "REQUIRED"
    },
    {
        "name": "kind",
        "type": "STRING",
        "mode": "REQUIRED"
    },
    {
        "name": "model_name",
        "type": "STRING",
        "mode": "REQUIRED"
    },
    {
        "name": "embeddings",
        "type": "FLOAT64",
        "mode": "REPEATED"
    }
]
EOF
}

# trunk-ignore(checkov/CKV_GCP_80)
resource "google_bigquery_table" "media_ds_media" {
  dataset_id = google_bigquery_dataset.media_ds.dataset_id
  table_id   = "media"
  deletion_protection = true
  schema = <<EOF
[
    {
        "name": "id",
        "type": "STRING",
        "mode": "REQUIRED"
    },
    {
        "name": "create_date",
        "type": "TIMESTAMP",
        "mode": "REQUIRED"
    },
    {
        "name": "title",
        "type": "STRING",
        "mode": "REQUIRED"
    },
    {
        "name": "category",
        "type": "STRING",
        "mode": "REQUIRED"
    },
    {
        "name": "summary",
        "type": "STRING",
        "mode": "REQUIRED"
    },
    {
        "name": "media_url",
        "type": "STRING",
        "mode": "REQUIRED"
    },
    {
        "name": "length_in_seconds",
        "type": "INTEGER",
        "mode": "NULLABLE"
    },
    {
        "name": "director",
        "type": "STRING",
        "mode": "NULLABLE"
    },
    {
        "name": "release_year",
        "type": "INTEGER",
        "mode": "NULLABLE"
    },
    {
        "name": "genre",
        "type": "STRING",
        "mode": "NULLABLE"
    },
    {
        "name": "rating",
        "type": "STRING",
        "mode": "NULLABLE"
    },
    {
        "name": "cast",
        "type": "RECORD",
        "mode": "REPEATED",
        "fields": [
            {
                "name": "character_name",
                "type": "STRING",
                "mode": "NULLABLE"
            },
            {
                "name": "actor_name",
                "type": "STRING",
                "mode": "NULLABLE"
            }
        ]
    },
    {
        "name": "segments",
        "type": "RECORD",
        "mode": "REPEATED",
        "fields": [
            {
                "name": "sequence",
                "type": "INTEGER",
                "mode": "REQUIRED"
            },
            {
                "name": "tokens_to_generate",
                "type": "INTEGER",
                "mode": "NULLABLE"
            },
            {
                "name": "tokens_generated",
                "type": "INTEGER",
                "mode": "NULLABLE"
            },
            {
                "name": "start",
                "type": "STRING",
                "mode": "NULLABLE"
            },
            {
                "name": "end",
                "type": "STRING",
                "mode": "NULLABLE"
            },
            {
                "name": "script",
                "type": "STRING",
                "mode": "NULLABLE"
            },
            {
                "name": "start_ms",
                "type": "INTEGER",
                "mode": "NULLABLE"
            },
            {
                "name": "end_ms",
                "type": "INTEGER",
                "mode": "NULLABLE"
            },
            {
                "name": "boundary_source",
                "type": "STRING",
                "mode": "NULLABLE"
            },
            {
                "name": "transcript",
                "type": "STRING",
                "mode": "NULLABLE"
            },
            {
                "name": "shots",
                "type": "RECORD",
                "mode": "REPEATED",
                "fields": [
                    {
                        "name": "index",
                        "type": "INTEGER",
                        "mode": "NULLABLE"
                    },
                    {
                        "name": "start_ms",
                        "type": "INTEGER",
                        "mode": "NULLABLE"
                    },
                    {
                        "name": "end_ms",
                        "type": "INTEGER",
                        "mode": "NULLABLE"
                    },
                    {
                        "name": "transition_in",
                        "type": "STRING",
                        "mode": "NULLABLE"
                    },
                    {
                        "name": "transition_out",
                        "type": "STRING",
                        "mode": "NULLABLE"
                    },
                    {
                        "name": "transition_in_reason",
                        "type": "STRING",
                        "mode": "NULLABLE"
                    },
                    {
                        "name": "transition_out_reason",
                        "type": "STRING",
                        "mode": "NULLABLE"
                    },
                    {
                        "name": "description",
                        "type": "STRING",
                        "mode": "NULLABLE"
                    },
                    {
                        "name": "shot_size",
                        "type": "STRING",
                        "mode": "NULLABLE"
                    },
                    {
                        "name": "camera_angle",
                        "type": "STRING",
                        "mode": "NULLABLE"
                    },
                    {
                        "name": "camera_movement",
                        "type": "STRING",
                        "mode": "NULLABLE"
                    },
                    {
                        "name": "on_screen_text",
                        "type": "STRING",
                        "mode": "NULLABLE"
                    },
                    {
                        "name": "people",
                        "type": "STRING",
                        "mode": "REPEATED"
                    },
                    {
                        "name": "inferred_names",
                        "type": "STRING",
                        "mode": "REPEATED"
                    }
                ]
            }
        ]
    },
    {
        "name": "frame_rate",
        "type": "STRING",
        "mode": "NULLABLE"
    },
    {
        "name": "transcript_uri",
        "type": "STRING",
        "mode": "NULLABLE"
    },
    {
        "name": "transcript_status",
        "type": "STRING",
        "mode": "NULLABLE"
    },
    {
        "name": "transcript_coverage",
        "type": "FLOAT",
        "mode": "NULLABLE"
    },
    {
        "name": "shot_grammar_vocab",
        "type": "STRING",
        "mode": "NULLABLE"
    }
]
EOF
}

# trunk-ignore(checkov/CKV_GCP_80)
resource "google_bigquery_table" "media_ds_asset_profile" {
  dataset_id          = google_bigquery_dataset.media_ds.dataset_id
  table_id            = "asset_profile"
  deletion_protection = true
  schema = <<EOF
[
    {
        "name": "media_id",
        "type": "STRING",
        "mode": "REQUIRED"
    },
    {
        "name": "profile_id",
        "type": "STRING",
        "mode": "REQUIRED"
    },
    {
        "name": "profile_version",
        "type": "STRING",
        "mode": "NULLABLE"
    },
    {
        "name": "method",
        "type": "STRING",
        "mode": "NULLABLE"
    },
    {
        "name": "confidence",
        "type": "FLOAT64",
        "mode": "NULLABLE"
    },
    {
        "name": "evidence",
        "type": "JSON",
        "mode": "NULLABLE"
    },
    {
        "name": "candidates",
        "type": "JSON",
        "mode": "NULLABLE"
    },
    {
        "name": "overridden_by",
        "type": "STRING",
        "mode": "NULLABLE"
    },
    {
        "name": "run_id",
        "type": "STRING",
        "mode": "NULLABLE"
    },
    {
        "name": "created_at",
        "type": "TIMESTAMP",
        "mode": "REQUIRED"
    }
]
EOF
}

# trunk-ignore(checkov/CKV_GCP_80)
resource "google_bigquery_table" "media_ds_segment_concepts" {
  dataset_id          = google_bigquery_dataset.media_ds.dataset_id
  table_id            = "segment_concepts"
  deletion_protection = true
  time_partitioning {
    type  = "DAY"
    field = "created_at"
  }
  clustering = ["media_id", "scheme"]
  schema = <<EOF
[
    {
        "name": "media_id",
        "type": "STRING",
        "mode": "REQUIRED"
    },
    {
        "name": "sequence_number",
        "type": "INTEGER",
        "mode": "REQUIRED"
    },
    {
        "name": "profile_id",
        "type": "STRING",
        "mode": "NULLABLE"
    },
    {
        "name": "axis",
        "type": "STRING",
        "mode": "REQUIRED"
    },
    {
        "name": "scheme",
        "type": "STRING",
        "mode": "REQUIRED"
    },
    {
        "name": "scheme_version",
        "type": "STRING",
        "mode": "REQUIRED"
    },
    {
        "name": "concept_id",
        "type": "STRING",
        "mode": "REQUIRED"
    },
    {
        "name": "start_tc",
        "type": "STRING",
        "mode": "NULLABLE"
    },
    {
        "name": "end_tc",
        "type": "STRING",
        "mode": "NULLABLE"
    },
    {
        "name": "confidence",
        "type": "FLOAT64",
        "mode": "NULLABLE"
    },
    {
        "name": "evidence",
        "type": "JSON",
        "mode": "NULLABLE"
    },
    {
        "name": "method",
        "type": "STRING",
        "mode": "NULLABLE"
    },
    {
        "name": "model",
        "type": "STRING",
        "mode": "NULLABLE"
    },
    {
        "name": "prompt_hash",
        "type": "STRING",
        "mode": "NULLABLE"
    },
    {
        "name": "schema_hash",
        "type": "STRING",
        "mode": "NULLABLE"
    },
    {
        "name": "run_id",
        "type": "STRING",
        "mode": "NULLABLE"
    },
    {
        "name": "created_at",
        "type": "TIMESTAMP",
        "mode": "REQUIRED"
    }
]
EOF
}

# trunk-ignore(checkov/CKV_GCP_80)
resource "google_bigquery_table" "media_ds_grounding_rejects" {
  dataset_id          = google_bigquery_dataset.media_ds.dataset_id
  table_id            = "grounding_rejects"
  deletion_protection = true
  schema = <<EOF
[
    {
        "name": "media_id",
        "type": "STRING",
        "mode": "REQUIRED"
    },
    {
        "name": "sequence_number",
        "type": "INTEGER",
        "mode": "NULLABLE"
    },
    {
        "name": "axis",
        "type": "STRING",
        "mode": "NULLABLE"
    },
    {
        "name": "reason",
        "type": "STRING",
        "mode": "REQUIRED"
    },
    {
        "name": "payload",
        "type": "JSON",
        "mode": "NULLABLE"
    },
    {
        "name": "run_id",
        "type": "STRING",
        "mode": "NULLABLE"
    },
    {
        "name": "created_at",
        "type": "TIMESTAMP",
        "mode": "REQUIRED"
    }
]
EOF
}

# trunk-ignore(checkov/CKV_GCP_80)
resource "google_bigquery_table" "media_ds_asset_concepts" {
  dataset_id          = google_bigquery_dataset.media_ds.dataset_id
  table_id            = "asset_concepts"
  deletion_protection = false
  depends_on = [
    google_bigquery_table.media_ds_asset_profile,
    google_bigquery_table.media_ds_segment_concepts,
  ]
  view {
    use_legacy_sql = false
    query          = <<EOF
WITH latest_runs AS (
  SELECT
    media_id,
    run_id
  FROM `${google_bigquery_table.media_ds_asset_profile.project}.${google_bigquery_table.media_ds_asset_profile.dataset_id}.${google_bigquery_table.media_ds_asset_profile.table_id}`
  QUALIFY ROW_NUMBER() OVER (
    PARTITION BY media_id
    ORDER BY created_at DESC, run_id DESC
  ) = 1
)
SELECT
  sc.media_id,
  sc.axis,
  sc.scheme,
  sc.scheme_version,
  sc.concept_id,
  COUNT(DISTINCT sc.sequence_number) AS segment_count,
  AVG(sc.confidence) AS avg_confidence,
  MAX(sc.confidence) AS max_confidence,
  MAX(sc.created_at) AS last_grounded_at
FROM `${google_bigquery_table.media_ds_segment_concepts.project}.${google_bigquery_table.media_ds_segment_concepts.dataset_id}.${google_bigquery_table.media_ds_segment_concepts.table_id}` AS sc
JOIN latest_runs AS lr
  ON sc.media_id = lr.media_id
  AND (sc.run_id = lr.run_id OR (sc.run_id IS NULL AND lr.run_id IS NULL))
GROUP BY sc.media_id, sc.axis, sc.scheme, sc.scheme_version, sc.concept_id
EOF
  }
}