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

terraform {
  required_version = ">= 0.12"
  required_providers {
    google = {
      source  = "hashicorp/google"
      version = "~> 6.5.0"
    }
  }
}

locals {
  concepts_schema = <<EOF
[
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
        "name": "pref_label",
        "type": "STRING",
        "mode": "NULLABLE"
    },
    {
        "name": "alt_labels",
        "type": "STRING",
        "mode": "REPEATED"
    },
    {
        "name": "definition",
        "type": "STRING",
        "mode": "NULLABLE"
    },
    {
        "name": "broader",
        "type": "STRING",
        "mode": "REPEATED"
    },
    {
        "name": "path",
        "type": "STRING",
        "mode": "REPEATED"
    },
    {
        "name": "depth",
        "type": "INTEGER",
        "mode": "NULLABLE"
    },
    {
        "name": "status",
        "type": "STRING",
        "mode": "NULLABLE"
    },
    {
        "name": "replaced_by",
        "type": "STRING",
        "mode": "NULLABLE"
    },
    {
        "name": "flags",
        "type": "STRING",
        "mode": "REPEATED"
    },
    {
        "name": "attributes",
        "type": "JSON",
        "mode": "NULLABLE"
    },
    {
        "name": "embedding",
        "type": "FLOAT64",
        "mode": "REPEATED"
    },
    {
        "name": "embedding_model",
        "type": "STRING",
        "mode": "NULLABLE"
    },
    {
        "name": "loaded_at",
        "type": "TIMESTAMP",
        "mode": "NULLABLE"
    }
]
EOF

  mappings_schema = <<EOF
[
    {
        "name": "from_scheme",
        "type": "STRING",
        "mode": "REQUIRED"
    },
    {
        "name": "from_version",
        "type": "STRING",
        "mode": "REQUIRED"
    },
    {
        "name": "from_id",
        "type": "STRING",
        "mode": "REQUIRED"
    },
    {
        "name": "relation",
        "type": "STRING",
        "mode": "REQUIRED"
    },
    {
        "name": "to_scheme",
        "type": "STRING",
        "mode": "REQUIRED"
    },
    {
        "name": "to_version",
        "type": "STRING",
        "mode": "NULLABLE"
    },
    {
        "name": "to_id",
        "type": "STRING",
        "mode": "REQUIRED"
    },
    {
        "name": "provenance",
        "type": "STRING",
        "mode": "NULLABLE"
    },
    {
        "name": "approved_by",
        "type": "STRING",
        "mode": "NULLABLE"
    }
]
EOF

  manifests_schema = <<EOF
[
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
        "name": "tier",
        "type": "INTEGER",
        "mode": "REQUIRED"
    },
    {
        "name": "loader",
        "type": "STRING",
        "mode": "REQUIRED"
    },
    {
        "name": "publisher",
        "type": "STRING",
        "mode": "NULLABLE"
    },
    {
        "name": "source_url",
        "type": "STRING",
        "mode": "NULLABLE"
    },
    {
        "name": "source_path",
        "type": "STRING",
        "mode": "NULLABLE"
    },
    {
        "name": "license",
        "type": "STRING",
        "mode": "NULLABLE"
    },
    {
        "name": "redistributable",
        "type": "BOOLEAN",
        "mode": "NULLABLE"
    },
    {
        "name": "sha256",
        "type": "STRING",
        "mode": "REQUIRED"
    },
    {
        "name": "concept_count",
        "type": "INTEGER",
        "mode": "REQUIRED"
    },
    {
        "name": "active_count",
        "type": "INTEGER",
        "mode": "REQUIRED"
    },
    {
        "name": "mapping_count",
        "type": "INTEGER",
        "mode": "REQUIRED"
    },
    {
        "name": "skipped_count",
        "type": "INTEGER",
        "mode": "REQUIRED"
    },
    {
        "name": "warning_count",
        "type": "INTEGER",
        "mode": "REQUIRED"
    },
    {
        "name": "embedding_model",
        "type": "STRING",
        "mode": "NULLABLE"
    },
    {
        "name": "loaded_at",
        "type": "TIMESTAMP",
        "mode": "REQUIRED"
    }
]
EOF
}

# trunk-ignore(checkov/CKV_GCP_81)
resource "google_bigquery_dataset" "ontology" {
  dataset_id                 = var.ontology_dataset_id
  description                = "Tier 1 controlled-vocabulary registry (concepts, crosswalk mappings, and load manifests)"
  location                   = var.location
  delete_contents_on_destroy = false
  max_time_travel_hours      = 96
}

# trunk-ignore(checkov/CKV_GCP_80)
resource "google_bigquery_table" "ontology_concepts" {
  dataset_id          = google_bigquery_dataset.ontology.dataset_id
  table_id            = "concepts"
  deletion_protection = true
  clustering          = ["scheme", "scheme_version"]
  schema              = local.concepts_schema
}

# trunk-ignore(checkov/CKV_GCP_80)
resource "google_bigquery_table" "ontology_mappings" {
  dataset_id          = google_bigquery_dataset.ontology.dataset_id
  table_id            = "mappings"
  deletion_protection = true
  clustering          = ["from_scheme", "from_version"]
  schema              = local.mappings_schema
}

# trunk-ignore(checkov/CKV_GCP_80)
resource "google_bigquery_table" "ontology_manifests" {
  dataset_id          = google_bigquery_dataset.ontology.dataset_id
  table_id            = "manifests"
  deletion_protection = true
  schema              = local.manifests_schema
}

# trunk-ignore(checkov/CKV_GCP_81)
resource "google_bigquery_dataset" "ontology_restricted" {
  count                      = var.enable_restricted_ontology ? 1 : 0
  dataset_id                 = var.restricted_dataset_id
  description                = "Opt-in restricted dataset for Tier 2 controlled vocabularies"
  location                   = var.location
  delete_contents_on_destroy = false
  max_time_travel_hours      = 96
}

# trunk-ignore(checkov/CKV_GCP_80)
resource "google_bigquery_table" "ontology_restricted_concepts" {
  count               = var.enable_restricted_ontology ? 1 : 0
  dataset_id          = google_bigquery_dataset.ontology_restricted[0].dataset_id
  table_id            = "concepts"
  deletion_protection = true
  clustering          = ["scheme", "scheme_version"]
  schema              = local.concepts_schema
}

# trunk-ignore(checkov/CKV_GCP_80)
resource "google_bigquery_table" "ontology_restricted_mappings" {
  count               = var.enable_restricted_ontology ? 1 : 0
  dataset_id          = google_bigquery_dataset.ontology_restricted[0].dataset_id
  table_id            = "mappings"
  deletion_protection = true
  clustering          = ["from_scheme", "from_version"]
  schema              = local.mappings_schema
}

# trunk-ignore(checkov/CKV_GCP_80)
resource "google_bigquery_table" "ontology_restricted_manifests" {
  count               = var.enable_restricted_ontology ? 1 : 0
  dataset_id          = google_bigquery_dataset.ontology_restricted[0].dataset_id
  table_id            = "manifests"
  deletion_protection = true
  schema              = local.manifests_schema
}
