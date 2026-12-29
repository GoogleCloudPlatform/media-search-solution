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

resource "google_storage_bucket" "media_low_res_resources" {
  name                        = var.low_res_bucket
  location                    = var.region
  uniform_bucket_level_access = true
  force_destroy               = true
  public_access_prevention    = "enforced"
  versioning {
    enabled = false
  }
  logging {
    log_bucket        = "media_logs"
    log_object_prefix = "media-logs"
  }
  lifecycle_rule {
    condition {
      age            = 1
      matches_prefix = ["_derived/clips/"]
    }
    action {
      type = "Delete"
    }
  }
}
