#!/usr/bin/env bash
#
# Copyright 2024 Google LLC
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     https://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.
#
# Author: kingman (Charlie Wang)

# This script cleans up all resources associated with a specific media file.
# It deletes the file from both high-resolution and low-resolution
# Cloud Storage buckets and removes corresponding entries from BigQuery tables.

set -euo pipefail

# --- Helper Functions ---
info() {
  echo "[INFO]    $*"
}

error() {
  echo "[ERROR]   $*" >&2
  exit 1
}

# --- Main Logic ---
main() {
  if [[ $# -ne 1 ]]; then
    echo "Usage: $0 <media_file_name>"
    echo "  <media_file_name>: The name of the video file to clean up (e.g., 'my_video.mp4')."
    exit 1
  fi

  local media_file_name="$1"
  info "Starting cleanup for media file: ${media_file_name}"

  local terraform_dir="build/terraform"
  if [[ ! -d "${terraform_dir}" ]]; then
      error "Terraform directory not found at '${terraform_dir}'. Please run this script from the project root directory."
  fi

  # Get configuration from Terraform outputs
  info "Fetching configuration from Terraform..."
  local project_id
  project_id=$(terraform -chdir="${terraform_dir}" output -raw project_id)
  if [[ -z "${project_id}" ]]; then
      error "Could not retrieve project_id from Terraform outputs."
  fi

  local high_res_bucket
  high_res_bucket=$(terraform -chdir="${terraform_dir}" output -raw high_res_bucket)
  if [[ -z "${high_res_bucket}" ]]; then
      error "Could not retrieve high_res_bucket from Terraform outputs."
  fi

  local low_res_bucket
  low_res_bucket=$(terraform -chdir="${terraform_dir}" output -raw low_res_bucket)
  if [[ -z "${low_res_bucket}" ]]; then
      error "Could not retrieve low_res_bucket from Terraform outputs."
  fi

  local bq_dataset
  bq_dataset="media_ds"
  info "Using BigQuery dataset: ${bq_dataset}"

    # --- BigQuery Cleanup ---
  info "Cleaning up BigQuery records..."

  local table
  table="segment_embeddings"
  info "Deleting records from table: ${table}"
  bq query --project_id="${project_id}" --use_legacy_sql=false \
    --parameter="suffix:STRING:/${media_file_name}" \
    "DELETE FROM \`${project_id}.${bq_dataset}.${table}\` WHERE media_id IN (SELECT id FROM \`${project_id}.${bq_dataset}.media\` WHERE ENDS_WITH(media_url, @suffix))"
  local optional_table
  for optional_table in shot_embeddings; do
    if bq show "${project_id}:${bq_dataset}.${optional_table}" >/dev/null 2>&1; then
      info "Deleting records from table: ${optional_table}"
      bq query --project_id="${project_id}" --use_legacy_sql=false \
        --parameter="suffix:STRING:/${media_file_name}" \
        "DELETE FROM \`${project_id}.${bq_dataset}.${optional_table}\` WHERE media_id IN (SELECT id FROM \`${project_id}.${bq_dataset}.media\` WHERE ENDS_WITH(media_url, @suffix))" || \
        info "Warning: could not delete records from ${optional_table}; continuing."
    fi
  done
  table="media"
  bq query --project_id="${project_id}" --use_legacy_sql=false \
    --parameter="suffix:STRING:/${media_file_name}" \
    "DELETE FROM \`${project_id}.${bq_dataset}.${table}\` WHERE ENDS_WITH(media_url, @suffix)"

  # --- Cloud Storage Cleanup ---
  info "Cleaning up Cloud Storage files..."

  # High-resolution file
  local high_res_uri="gs://${high_res_bucket}/${media_file_name}"
  if gcloud storage objects list --stat --fetch-encrypted-object-hashes "${high_res_uri}"; then
    info "Deleting high-resolution file: ${high_res_uri}"
    gcloud storage rm "${high_res_uri}"
  else
    info "High-resolution file not found, skipping: ${high_res_uri}"
  fi

  # Low-resolution file
  local low_res_uri="gs://${low_res_bucket}/${media_file_name}"
  if gcloud storage objects list --stat --fetch-encrypted-object-hashes "${low_res_uri}"; then
    info "Deleting low-resolution file: ${low_res_uri}"
    gcloud storage rm "${low_res_uri}"
  else
    info "Low-resolution file not found, skipping: ${low_res_uri}"
  fi

  # Derived data written by the analysis job (transcript chunks, transcript, boundary candidates,
  # shot list, per-segment shot descriptions, shot thumbnails, and clips that a failed job left behind)
  local chunks_uri="gs://${low_res_bucket}/_derived/transcripts/${media_file_name}/"
  if gcloud storage ls "${chunks_uri}" >/dev/null 2>&1; then
    info "Deleting transcript chunks: ${chunks_uri}"
    gcloud storage rm -r "${chunks_uri}"
  fi
  local shot_descriptions_uri="gs://${low_res_bucket}/_derived/shot_descriptions/${media_file_name}/"
  if gcloud storage ls "${shot_descriptions_uri}" >/dev/null 2>&1; then
    info "Deleting shot descriptions: ${shot_descriptions_uri}"
    gcloud storage rm -r "${shot_descriptions_uri}"
  fi
  local thumbnails_uri="gs://${low_res_bucket}/_derived/thumbnails/${media_file_name}/"
  if gcloud storage ls "${thumbnails_uri}" >/dev/null 2>&1; then
    info "Deleting shot thumbnails: ${thumbnails_uri}"
    gcloud storage rm -r "${thumbnails_uri}"
  fi
  local clips_uri="gs://${low_res_bucket}/_derived/clips/${media_file_name}/"
  if gcloud storage ls "${clips_uri}" >/dev/null 2>&1; then
    info "Deleting clips: ${clips_uri}"
    gcloud storage rm -r "${clips_uri}"
  fi
  local kind
  for kind in transcripts boundaries shots; do
    local derived_uri="gs://${low_res_bucket}/_derived/${kind}/${media_file_name}.json"
    if gcloud storage objects list --stat --fetch-encrypted-object-hashes "${derived_uri}" >/dev/null 2>&1; then
      info "Deleting derived file: ${derived_uri}"
      gcloud storage rm "${derived_uri}"
    fi
  done

  info "Cleanup for '${media_file_name}' completed successfully."
}

main "$@"
