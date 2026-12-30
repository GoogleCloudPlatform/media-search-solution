<!--
 Copyright 2025 Google, LLC
 
 Licensed under the Apache License, Version 2.0 (the "License");
 you may not use this file except in compliance with the License.
 You may obtain a copy of the License at
 
     https://www.apache.org/licenses/LICENSE-2.0
 
 Unless required by applicable law or agreed to in writing, software
 distributed under the License is distributed on an "AS IS" BASIS,
 WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 See the License for the specific language governing permissions and
 limitations under the License.
-->
# Media Metadata Extraction & Search

## Overview

The Media Search Solution is a comprehensive, cloud-native application designed for organizations and developers who need to manage, analyze, and search large libraries of video content. By leveraging the power of Google Cloud and AI, this solution automates the entire process of video ingestion, metadata extraction, and intelligent analysis, making your video assets easily discoverable and queryable.

### What does it do?

When you deploy this solution, it sets up an automated pipeline on Google Cloud that:

1.  **Ingests Videos:** Watches for new video uploads to a designated Cloud Storage bucket.
1.  **Processes Media:** Automatically creates low-resolution proxy versions for efficient playback and analysis.
1.  **Extracts Intelligence:** Triggers Cloud Run jobs orchestrated by Cloud Workflows to analyze video content using Google's Gemini models and extract rich metadata, such as object detection, segment descriptions, and key topics.
1.  **Persists Data:** Stores all extracted metadata and analysis results in a structured BigQuery dataset.
1.  **Enables Search:** Deploys a secure web application on Cloud Run that allows users to perform powerful, AI-driven searches across the entire video library.

The end result is a fully functional, searchable video archive that transforms your raw video files into a valuable, queryable data source.

### Who is this for?

This solution is ideal for:

*   **Media & Entertainment companies** looking to catalog and search their vast archives of video content. These include specific sectors such as:
    -  News organizations
    -  Sports entities
    -  Film and television production companies
*   **Marketing and advertising agencies** needing to analyze video campaigns and identify trends.
*   **Developers or organizations** with substantial video libraries who are looking to build or enhance AI-powered search and analysis capabilities, especially those who prefer a "build" approach for greater control and customization.

### Technical Design

The processing pipeline is event-driven, triggered by file uploads to Cloud Storage. It uses Cloud Workflows to orchestrate a series of serverless Cloud Run Jobs for tasks like proxy generation and AI-based media analysis. This provides a robust and scalable architecture for handling media processing. The web front-end is a separate service running on Cloud Run.

## Project History

This Media Search Solution originated from the work of Ryan McGuinness,
available at: https://github.com/rrmcguinness/gcp-media-go.
It further incorporates modifications and enhancements by Jay Cherian and Gino Filicetti,
available at: https://github.com/jaycherian/gcp-go-media-search.

## Deployment Guide

This section provides step-by-step instructions for deploying the `Media Search Solution` on Google Cloud.

### Prerequisites
Before you begin, ensure you have an active Google Cloud project with billing enabled.

Once the project is set up, the identity deploying the Infrastructure-as-Code (IaC) resources needs the following [IAM Roles](https://cloud.google.com/iam/docs/roles-overview) on the target Google Cloud project:

**Note:** If you already have the broader role like `Owner` (`roles/owner`) or `Editor` (`roles/editor`) you can skip setting the specific role. However, best practices for security are to use least privilege, if so, follow these guidelines.

*   **Service Usage Admin** (`roles/serviceusage.serviceUsageAdmin`): To enable project APIs.
*   **Artifact Registry Admin** (`roles/artifactregistry.admin`): To create the container image repository.
*   **Storage Admin** (`roles/storage.admin`): To create Cloud Storage buckets.
*   **BigQuery Admin** (`roles/bigquery.admin`): To create the BigQuery dataset and tables.
*   **Service Account Admin** (`roles/iam.serviceAccountAdmin`): To create service accounts for Cloud Build and the Cloud Run service.
*   **Project IAM Admin** (`roles/resourcemanager.projectIamAdmin`): To grant project-level permissions to the newly created service accounts.
*   **Cloud Build Builder** (`roles/cloudbuild.builds.builder`): To run the build job that creates the container image.
*   **Cloud Run Admin** (`roles/run.admin`): To deploy the application to Cloud Run.
*   **IAP Policy Admin** (`roles/iap.admin`): To grant access to Application's web interface.

### Reference Architecture Diagram

![alt_text](images/architecture-diagram.png "image_tooltip")

### Create infrastructure resources on Google Cloud
1. **Set up your environment.** To deploy the solution, you can use [Cloud Shell](https://shell.cloud.google.com/?show=ide%2Cterminal), which comes pre-installed with the necessary tools. Alternatively, if you prefer a local terminal, ensure you have installed and configured the following:
    * [Git CLI](https://github.com/git-guides/install-git)
    * [Install](https://cloud.google.com/sdk/docs/install) and [initialize](https://cloud.google.com/sdk/docs/initializing) the gcloud CLI
    * [Terraform](https://developer.hashicorp.com/terraform/tutorials/gcp-get-started/install-cli)

1. **Clone the repository.** In your terminal, clone the solution's source code and change into the new directory:
    ```sh
    git clone https://github.com/GoogleCloudPlatform/media-search-solution.git
    cd media-search-solution
    ```
1. **Set script permissions.** Grant execute permission to all the script files in the `scripts` directory:
    ```sh
    chmod +x scripts/*.sh
    ```

1. **Run the setup script.** This script automates the initial setup by checking for required tools, logging you into Google Cloud, enabling necessary APIs, and creating a `terraform.tfvars` file from the example.
    ```sh
    scripts/setup_terraform.sh
    ```
1. **Configure your deployment variables.** The setup script created the `build/terraform/terraform.tfvars` file. Open this file and set the values for the following variables:

    |Terraform variable|Description|
    |---|---|
    |project_id|Your Google Cloud project ID.|
    |high_res_bucket|A unique name for the Cloud Storage bucket that will store high-resolution media (e.g., "media-high-res-your-project-id").|
    |low_res_bucket|A unique name for the Cloud Storage bucket that will store low-resolution media (e.g., "media-low-res-your-project-id").|
    |config_bucket|A unique name for the Cloud Storage bucket that will store solution configuration files (e.g., "media-search-configs-your-project-id").|
    |region|(Optional) The Google Cloud region for deployment. Defaults to `us-central1`.|

1. **Navigate to the Terraform directory**:
    ```sh
    cd build/terraform
    ```
1. **Initialize Terraform**:
    ```sh
    terraform init
    ```
    **NOTE:** When using Cloud Shell, the `terraform init` command can sometimes fail due to insufficient disk space. If you encounter an out-of-disk-space error, please follow the [Clearing disk space guide](https://docs.cloud.google.com/shell/docs/quotas-limits#clearing_disk_space) to free up space before proceeding.
1. **Deploy the resources.** Apply the Terraform configuration to create the Google Cloud resources. You will be prompted to review the plan and confirm the changes by typing `yes`:
    ```sh
    terraform apply
    ```
    The provisioning process may take approximately 30 minutes to complete.

    **NOTE:** During deployment, you might encounter a transient permission error related to the Eventarc Service Agent. This is often due to a brief delay in IAM permission propagation. If this occurs, wait a few minutes and then re-run the `terraform apply` command to resolve the issue.

### Deploy the Media Search service on Cloud Run
After Terraform has successfully created the infrastructure and built the container image, the final step is to deploy the application to Cloud Run and configure its access policies.

1. **Run the deployment script.** From your project root directory, execute the deployment script:
    ```bash
    cd ../..
    scripts/deploy_media_search.sh
    ```
    This script automates the following steps:
    *   Deploys the container to Cloud Run using the configuration from your Terraform outputs.
    *   Configures Identity-Aware Proxy (IAP) to secure your application.
    *   Prompts you to add IAP access policies for users or domains to access the web application.
    *   Prompts you to grant permissions for users or domains to upload files to the high-resolution bucket and view files in the low-resolution bucket.

    The script takes approximately 5 minutes to complete. Once finished, it will output the URL for the Media Search application.

    **NOTE:** IAP for Cloud Run is in Preview. This feature is subject to the "Pre-GA Offerings Terms" in the General Service Terms section of the Service Specific Terms. Pre-GA features are available "as is" and might have limited support. For official IAP setup, follow the [Enable IAP for load balancer guide](https://cloud.google.com/iap/docs/enabling-cloud-run#enable-from-iap)

## Usage Guide

This guide walks you through the basic steps of using the Media Search solution after it has been successfully deployed.

### 1. Accessing the Media Search Application

Once the deployment script finishes, it will output the URL for your Media Search web application.

1.  Open a web browser and navigate to the URL provided by the `deploy_media_search.sh` script.

    Here is an example of the URL:
    ```
    you can now access your service at: https://media-search-594050280394.us-central1.run.app 
    ```

1.  You will be prompted to sign in with a Google account. Ensure you are using an account that has been granted "IAP-secured Web App User" permissions during the deployment step.

### 2. Testing the Video Processing Pipeline

To test the end-to-end processing workflow, you need to upload a video file to the high-resolution Cloud Storage bucket created during deployment.

#### 2.1. Uploading a Video

**Option 1:**  Run the following command to get a URL to the Google Cloud console. Navigate to the URL in a web browser and upload your video file through the UI.

```sh
echo "https://console.cloud.google.com/storage/browser/$(terraform -chdir="build/terraform" output -raw high_res_bucket)?project=$(terraform -chdir="build/terraform" output -raw project_id)"
```

**Option 2:**.  Use the `gcloud storage` command-line tool to upload a video file. Replace `<YOUR_VIDEO_FILE>` with the path to your video.

```sh
gcloud storage cp <YOUR_VIDEO_FILE> gs://$(terraform -chdir="build/terraform" output -raw high_res_bucket)/
```

Uploading a file to this bucket automatically triggers the video processing workflow.

#### 2.2. Monitoring the Workflow

You can monitor the progress of the video processing by viewing the execution logs of the Cloud Run Jobs. The following command will generate a URL to the Google Cloud console where you can view the jobs executions detail, and drill into exection logs.

- For the proxy generation job, run the following command:

```sh
echo "https://console.cloud.google.com/run/jobs/details/$(terraform -chdir="build/terraform" output -raw cloud_run_region)/generate-proxy-job/executions?project=$(terraform -chdir="build/terraform" output -raw project_id)"
```

- For the media analysis job, run the following command:

```sh
echo "https://console.cloud.google.com/run/jobs/details/$(terraform -chdir="build/terraform" output -raw cloud_run_region)/media-analysis-job/executions?project=$(terraform -chdir="build/terraform" output -raw project_id)"
```

Each entry in the list corresponds to the processing of a single video file. You can monitor the status of your jobs (e.g., `Succeeded`, `Failed`) directly from this list.
To identify which video a specific job processed and to view its detailed logs:
1. Click on an execution in the list to open its details page.
1. Navigate to the YAML tab and find the `INPUT_FILE` environment variable to see the path of the processed video file.
1. To view detailed logs, switch back to the `Tasks` tab and click `View Logs`. A key log entry to watch for in the analysis job is `Persisting batch of n segment summaries...`, which indicates that the video analysis is complete and the metadata is being written to BigQuery.

#### 2.3. Understanding the Workflow

Two distinct workflows are triggered:
1. Proxy-generation-workflow
2. Analyze-workflow

**Important:** For optimal performance and to minimize run time and the number of video segments, it is recommended that video durations remain between 45 minutes and 1 hour, if possible.

- The proxy generation workflow processes the submitted video, converting it into the appropriate format for the Analyze workflow. Upon completion, the processed file is stored in the low-resolution Google Cloud Storage Bucket, which then triggers the Analyze workflow. The proxy is an H.264 MP4 at most 740 px wide (smaller sources keep their size; they are never upscaled), with the MP4 index at the start of the file so the analysis can read any time range quickly.

- The Analyze workflow processes the formatted video generated by the proxy generation workflow, performing several key actions:
    The Vertex AI Gemini model identifies and segments video content based on the defined prompt segment definitions. Also the Gemini model generates a summary of the entire video and each individual segment. Additionally, the AI model extracts any attributes specified in the prompt.

##### Transcript-aware segmentation

By default (`[transcription]` and `[segmentation]` in `configs/.env.toml`) the Analyze job:

1. Probes the exact duration and frame rate, and detects shot cuts and silences with ffmpeg.
2. Transcribes the speech with `gemini-3.5-transcribe` (word timestamps; media longer than 14 minutes is split into overlapping chunks and stitched). Each chunk is its own resumable step: a finished chunk is never requested again, a rate-limited chunk is retried with exponential backoff, and if it still fails the job exits and Cloud Run's task retry resumes with only the missing chunks. On the last attempt a chunk that still fails is recorded as missing, and the transcript is saved as `partial` with its gaps. Chunks that stop early or leave stretches of more than 60 seconds without words (that detected silences don't explain) are re-requested once for that span. If that quick re-request fails, the chunk keeps its main transcription, and after all chunks are done the span gets a second pass with the full retry window (as its own resumable step). A span that still fails on the last attempt is listed as `unchecked`: it counts against coverage and makes the transcript `partial`, because it may hold speech that was never transcribed. Media without an audio track skips transcription (`no_audio`); a chunk where the model finds no words at all (music or ambience only) is not re-requested, and media without speech is stored with `has_speech: false` and no transcript text. The transcript is stored at `gs://<low-res bucket>/_derived/transcripts/<file>.json`; its `status` (`ok`, `partial`, `failed`, `no_audio`) and coverage are also stored on the BigQuery media row (`transcript_status`, `transcript_coverage`).
3. Runs the segmentation model on **overlapping 5-minute windows** (1-minute overlap) with the window's transcript in the prompt. Each window only contributes boundaries from its middle part, so no window edge can force a break; near-duplicate boundaries from neighbouring windows are merged.
4. Snaps every boundary to the nearest detected visual transition within 5 s (`transition_snap_window_ms`) when `[segmentation] snap_transitions = true`: strong cuts (`cut`), motion-guarded soft cuts (`soft_cut`), black/white fades or dips (`fade`), and gradual transitions/dissolves (`dissolve`), detected in the same single ffmpeg decode via an 8 fps `32×24` grayscale stream. Transitions inside an inter-utterance pause are tagged `+gap`, and transitions inside speech are kept and tagged `+speech` when `snap_inside_speech = true` (overlapping utterances are included in both segments' transcripts so no words are dropped; evaluation rounds with `evaluate-pipeline-quality` require the transition/fallback speech-split scorer update to score `+speech` transitions separately). When no transition is within reach, the boundary falls back to a speech pause (`gap`) or silence (`silence`) within 1.5 s (`snap_window_ms`), or the frame-quantized `model` time. Segment times are stored with millisecond precision (`start_ms`, `end_ms`) aligned to video frames, together with `boundary_source` and the segment's transcript. Set `snap_transitions = false` to revert to snapping only to raw cuts above `scene_threshold` outside speech within `snap_window_ms`.
5. Lists the shots inside each segment (`[shots]`). Shots are cut on scene scores measured after repeated frames are dropped (`drop_repeated_frames`): film transferred to video often repeats one frame in five (24 fps film in 29.97 fps video), and because ffmpeg's scene score measures the change in difference between frames, the frame after each repeat scores high whenever the camera moves. The same ffmpeg pass therefore also scores the frames after `mpdecimate=max=1`, which drops a frame that repeats the one before it but never two in a row, so a hold, flash or fade is never dropped entirely. Every frame whose score is at least `cut_threshold` (0.12) is a shot cut, except a weaker one (below `scene_threshold`) with `motion_neighbours` or more other high-scoring frames around it, which is camera movement (`motion_guard`). Cuts less than `min_shot_ms` (500 ms) apart, or from a segment edge, count once. A shot that crosses a segment boundary is split in two, so every shot belongs to one segment; its `transition_in` and `transition_out` are `start`, `end`, `cut`, `fade`, `dissolve`, or `segment` (with `transition_in_reason` / `transition_out_reason` set to `no_transition_detected` when `snap_transitions` is on and no transition was within reach). The list is written to `gs://<low-res bucket>/_derived/shots/<file>.json` with the settings it was built with, including which scores were used (`frames`). The cut pass keeps every frame scoring at least `score_floor` (0.08) with its score in `_derived/boundaries/<file>.json` (`cuts`, and `cuts_dedup` after repeated frames are dropped), plus `fades` and `transitions` when `snap_transitions` is on (stored with loose floors so snapping thresholds can be tuned without re-decoding). When `[shots] describe = true` (the default in `configs/.env.toml`; omitted defaults to `false`), the segment step also describes each detected shot and labels its shot size, camera angle, and camera movement using MovieLabs Creative Vocabulary v1.0 terms (see `NOTICE`). By default (`describe_mode = "frames"`), Pass 1 produces the compact segment summary (`{sequence, start, end, script}`) and Pass 2 describes shots in frame-anchored chunks (`describe_chunk_size = 10`) using adaptive ffmpeg JPEG sampling (`describe_frames = "adaptive"`, `describe_max_frames = 6`, `describe_media_resolution = "low"`, `describe_thinking_level = "low"`); set `describe_mode = "video"` for the single-call video prompt. `inferred_names` is limited to names from supplied context (summary, transcript, cast, or credits) and omitted from API responses unless `[shots] expose_inferred_names = true`. Descriptions are stored under `gs://<low-res bucket>/_derived/shot_descriptions/<file>/<sequence>.json` rather than in GCS object custom metadata so long media never hits metadata limits; failed or mismatched chunks are retried once and then omitted so a segment never fails because of shots. During persistence, matching shot descriptions are merged with the authoritative detected times and transitions into `segments.shots` on `media_ds.media` (returned by both `MediaService.Get` and `MediaService.GetSegment`), with the vocabulary version recorded in `shot_grammar_vocab`.
6. Sends every window, every segment and the content-type check (the first 30 seconds) to Gemini as **its own clip** instead of a time range inside the whole proxy. A request for a range inside the proxy takes longer the bigger the proxy is (about 2 minutes per segment on a 584 MB feature-film proxy), while the same range sent as its own file takes seconds. Each clip is cut from the proxy with an ffmpeg stream copy (no re-encoding), from the keyframe at or before the span to one second after it. It is sent from its first frame, because in a clip the model counts time from the start of the file: the length and transcript in the prompt, and the times in the answer, are measured from the clip's keyframe. Windows always use their clip; boundaries before a window's middle part, including the clip's lead-in, are ignored as before. A segment uses its clip only when the keyframe is at most 1 second before the segment start, which is usual for segments that start on a shot cut; otherwise it's sent as a range inside the whole proxy, as before, so the model never sees more than a second of the previous segment. The job logs how many segment requests used a clip (`Segment requests: …`). Clips are stored at `gs://<low-res bucket>/_derived/clips/<file>/` (`<sequence>.mp4` for segments, `window_<start>_<end>.mp4` for windows, `content_type.mp4`), deleted right after each request finishes, and swept again when the job ends. If a clip can't be cut, that request falls back to the range inside the whole proxy and the job logs a warning. Set `[segmentation] clip_segments = false` to always send ranges inside the whole proxy.

7. When `[shots] enabled = true`, `embed = true` (set in `configs/.env.toml`; omitted defaults to `false` in Go), and `big_query_data_source.shot_embedding_table` is set (`shot_embeddings`), a separate resumable step (`SHOT_EMBEDDING_STEP`) after segment embeddings embeds each persisted shot and writes rows to `media_ds.shot_embeddings` in batches of 100 using deterministic streaming insert IDs. Each non-empty shot gets a `text` embedding (combining description, people, and on-screen text) and, controlled by `visual_embedding`, either inline JPEG frame embeddings (`frames`, default: 1 midpoint frame for shots `< 350 ms`, and `frame_first`/`frame_middle`/`frame_last` for longer shots via `adaptiveFrameTimestampsMs`) or none (`none`). Requests are bounded by `embed_concurrency` (default `8`) and `[embedding_models.multi-lingual] max_requests_per_minute` (default `300` per job; lower in an environment overlay, for example to `100`, if your project Vertex AI quota is small), with per-call timeouts and exponential backoff on transient errors. If `media_ds.shot_embeddings` has not been created yet, the step logs a warning and skips shot embeddings instead of failing the job.

Set `[segmentation] mode = "chunked"` and `[transcription] enabled = false` to get the previous behaviour (back-to-back 300-second chunks, whole-second times). Objects under `_derived/` are never analyzed.

A job that crashes mid-request (for example OOM or SIGKILL) can leave clips behind; `scripts/cleanup_media_file.sh` (section 5) deletes them, and `build/terraform/modules/low_res/main.tf` configures a 1-day Cloud Storage lifecycle rule to automatically delete leftover objects under `_derived/clips/` without touching transcripts, boundary candidates, shot lists or shot descriptions (existing deployments pick up this rule on the next `terraform apply`).

`gemini-3.5-transcribe` is served on the `global`, `us` and `eu` locations; the analysis job uses the `global` endpoint.

To inspect the workflow, navigate to the Workflows page in the GCP console and click on the relevant workflow name.

![alt_text](images/image1.png "image_tooltip")

Each of the media files uploaded shall trigger an individual workflow: 

![alt_text](images/image2.png "image_tooltip")


#### 2.4. Troubleshooting the Workflow / Job

To ensure the workflow and its associated jobs execute correctly, without error, it is important to understand their core components.

To locate the file processed by the workflow, click on the execution ID. The name of the file being processed is found on Line 14 of the Input.

![alt_text](images/image3.png "image_tooltip")

Troubleshooting the workflow / job:

To inspect the job, navigate to the Cloud Run page within the GCP console, then click on the workflow name. Users can review the job logs by clicking "View logs."

![alt_text](images/image4.png "image_tooltip")

![alt_text](images/image5.png "image_tooltip")

After reviewing the job / issue, One can trigger the rerun of the workflow. 

Go to the Execution detail page, click the “Execute again” 

The other method is to follow the [DeveloperSetup Doc](docs/DeveloperSetup.md) on how to **Manually trigger pipeline executions**

##### Partial transcripts

A transcript chunk that still fails after its retries (for example because the model keeps answering HTTP 429) makes the job exit, and Cloud Run retries the task (up to 3 times) with only the chunks that are missing. If a chunk still fails on the last attempt, or the model rejects it permanently (for example HTTP 400), the job continues: the chunk is recorded as missing and the transcript is saved with status `partial`. The same happens to a span that couldn't be re-checked (listed under `unchecked`). Segmentation and search work as usual, but the time ranges listed in the transcript's `gaps` and `unchecked` may have no speech text, and `transcript_coverage` excludes them.

To find affected files:

```sql
SELECT media_url, transcript_status, transcript_coverage
FROM `media_ds.media`
WHERE transcript_status IN ('partial', 'failed')
```

A missing chunk is not retried automatically later: the job records it as a finished step so the rest of the analysis can complete. To get a complete transcript, wait until the transcription model is less busy, then re-run the analysis for the file as described in section 6 (clean up the file, then upload it again). Keeping `[transcription] max_concurrent_chunks` at 1 (the default) and uploading fewer long files at the same time reduces 429s.

### 3. Searching for Media Content

Once the processing is finished, you can use the web application to search for content within your video.

1.  Navigate back to the Media Search application URL in your browser.
2.  In the search bar, enter a free-text query related to the content of the video you uploaded. For example, if your video contains a segment with a car, you could search for "car".
3.  The application will display a list of video segments that have a high correlation with your search term. You can play the specific segments and view segment descriptions directly in the browser. When `big_query_data_source.shot_embedding_table` is configured, `GET /api/v1/media?s=&count=` (`count` defaults to `10`, clamped to `1–100`; non-integers return `400`) embeds the query once, searches `segment_text`, `shot_text`, and `shot_visual` (`3 × candidateK` candidates), collapses each shot list to unique segments (best shot wins) ranked `1, 2, 3…`, and fuses them with reciprocal rank fusion (RRF, `k=60`) in Go. Search results return compact segments (`sequence`, `start`, `end`, `script`, and optional `matched_shots` with `shot_index`, `start_ms`, `end_ms`, and per-list ranks), leaving full `shots[]` and `transcript` to `GET /api/v1/media/:id`. If `shot_embeddings` is missing or errors, search degrades gracefully to segment-only results.

**Note:** IAP permission changes can take up to 7 minutes to propagate. If you encounter a `You don't have access` page, please wait a few minutes and then refresh your browser.

**Note:** The first time the application loads content from Google Cloud Storage, Google's [Endpoint Verification](https://cloud.google.com/endpoint-verification/docs/overview) may prompt you to select a client certificate.
If this occurs, choose the certificate issued by `Google Endpoint Verification` from the list.

### 4. Customizing Media Analysis

The Media Search Solution is configured with general-purpose prompts for analyzing video content. However, to achieve the best results for your specific use case, it is highly recommended that you customize the AI prompts to align with the nature of your media library.

For example:
*   If you are analyzing **sports footage**, you might want to extract key plays, player names, and game statistics.
*   For **news reports**, you might focus on identifying speakers, locations, and key events.
*   For **product reviews**, extracting product names, features mentioned, and sentiment would be crucial.

By tailoring the prompts, you guide the AI to extract the most relevant and valuable metadata for your needs, which significantly enhances the accuracy and usefulness of the search results.

For detailed instructions on how to modify the content type, summary, and segment analysis prompts, please refer to the [Prompt Configuration Guide](docs/PromptConfiguration.md).

#### **4.1 Updating the prompt:**

In order to update the prompt, update the “.env.toml” in the config bucket of Cloud Storage.

Please look for the prompt_templates section. 

```
[prompt_templates.trailer]
system_instructions = """
```

After updating the prompt, please make sure the config bucket has the updated .env.toml file. Any new files uploaded to the “high-res” bucket shall be analyzed with the new prompt in the env.toml file. 

### 5. Cleaning Up a Media File

If you need to remove a specific video and all its associated data (including proxy files and metadata), you can use the `cleanup_media_file.sh` script. This is useful for testing or for removing content that is no longer needed.

The script performs the following actions:
*   Deletes the original video from the high-resolution Cloud Storage bucket.
*   Deletes the generated proxy video from the low-resolution Cloud Storage bucket.
*   Deletes the analysis job's data under `_derived/` in the low-resolution bucket: the transcript, the boundary candidates, the shot list, per-segment shot descriptions, and any clips a failed job left behind.
*   Deletes all associated metadata records from the BigQuery tables.

To run the cleanup script, execute the following command from the root of the repository, replacing `<VIDEO_FILE_NAME>` with the name of the file you want to delete (e.g., `my-test-video.mp4`):

```sh
scripts/cleanup_media_file.sh <VIDEO_FILE_NAME>
```
**Note:** BigQuery does not support DML operations (`UPDATE`, `DELETE`) on data recently streamed into a table.
Attempt to modify recently written rows will trigger the following error:

```
UPDATE or DELETE statement over table ... would affect rows in the streaming buffer, which is not supported
```

To resolve this, wait for the buffer to clear (this can take up to 90 minutes) before re-running the script. For more details, see [BigQuery DML Limitations](https://cloud.google.com/bigquery/docs/data-manipulation-language#limitations).


## 6. Re-running Media Analysis

There are several scenarios where a re-run of media analysis is necessary:
* **Prompt Updates:** Merely updating the .env.toml file will not automatically trigger a re-evaluation of existing media files.
* **Model Version Changes:** As the Gemini model evolves with Google's ongoing improvements, users may opt to re-process media files to leverage the latest model capabilities.

**Steps:**
1. Identify all media files requiring re-analysis.
2. Execute the "Cleaning up a media file" steps detailed in Section 5. This action will purge:
    - Files residing in both the "High-res" and "Low-res" buckets.
    - Associated media file records from the BigQuery data table.
3. Re-upload the original media file to the "High-res" bucket. This action will initiate analysis using the most current prompt.

## 7. Upgrading an Existing Deployment to a New Embedding Model

> **Release 1.2.0 also adds BigQuery columns** (`frame_rate`, `transcript_uri`, `transcript_status`, `transcript_coverage`, and `start_ms`, `end_ms`, `boundary_source`, `transcript` on segments), a workflow rule that skips `_derived/` objects, and analysis job settings (`max_retries`, `TASK_MAX_RETRIES`). Re-run the Terraform deployment (`terraform apply`) before processing new media; adding nullable columns doesn't touch existing rows. If you build and deploy the analysis image yourself instead of through Terraform, run `terraform apply` first: an analysis image from this release can't save results to a media table that doesn't have the new columns yet. Media IDs are now derived from the analyzed object name instead of the generated title, so re-processing an existing file creates a new ID: clean the file up first (section 5).


> **Unreleased shot-storage update:** adds nullable `shot_grammar_vocab` (`STRING`) and repeated `segments.shots` (`RECORD`) columns to `media_ds.media`. This is an additive BigQuery schema update with no backfill required; run `terraform apply` before deploying an analysis image built from this revision, and existing rows without shots remain readable.

> **Unreleased shot-embeddings update:** adds the `media_ds.shot_embeddings` BigQuery table (`google_bigquery_table.media_ds_shot_embeddings`). **Rollout order:** run `terraform apply` first so `shot_embeddings` exists, then deploy the updated analysis and API images and config (both search and the analysis job degrade gracefully with a warning if the table is missing). Default `[embedding_models.*] max_requests_per_minute` is `300` per job (matching `tools/reembed`); lower it in an environment overlay (for example to `100`) if your project Vertex AI quota is small. Use `tools/reembed -target=shots` or `-target=both` to backfill shot **text** embeddings (default remains `-target=segments`); visual shot embeddings require proxy access and are generated by the analysis pipeline.

> **Unreleased ontology-registry update:** adds the `ontology` BigQuery dataset (`concepts`, `mappings`, `manifests`), an opt-in `ontology_restricted` dataset (`enable_restricted_ontology = true` in Terraform) for Tier 2 taxonomies, and three additive grounding tables in `media_ds` (`asset_profile`, `segment_concepts`, `grounding_rejects`). Run `terraform apply` before loading vocabularies. `[ontology]` in `configs/.env.toml` defaults to `enabled = false`. Only small Tier 1 starter vocabularies are bundled under `configs/ontologies/data/` (`brand_safety_matrix`, whose category structure follows the publicly available GARM Brand Safety Floor + Suitability Framework (WFA) with original labels and definitions—not GARM-certified or endorsed—plus `km_trailer` and `km_episodic`, and third-party CC BY 4.0 MovieLabs Creative Vocabulary terms under `third_party/movielabs_creative_vocabulary/`); external Tier 1 (IPTC CC BY 4.0; MovieLabs OMC vocabulary CSV exports from `https://mc.movielabs.com/` under CC BY 4.0, with `https://github.com/MovieLabs/OMC` schemas under Apache-2.0) and Tier 2 taxonomies (IAB Tech Lab, EBU share-alike XML under `tier2/ebu_cs/`) are never committed to this repository—fetch them into a directory outside the repo with `scripts/fetch_taxonomies.sh` (pass `--include-tier2 --accept-tier2-license` or `--include-ebu-sa --ebu-cs-sha <sha> --accept-tier2-license` after reviewing upstream license and IPR terms) and load them with `cmd/msctl` (e.g., `go run ./cmd/msctl ontology validate -scheme=all` or `go run ./cmd/msctl ontology load -scheme=km_trailer -project=$PROJECT_ID`). Tier 2 schemes require `-include-tier2` and are routed exclusively to `-restricted-dataset` (`ontology_restricted`). Note that `ontology_restricted` keeps Tier 2 rows out of the default query path, but it is **not** an IAM boundary while the service account holds project-wide `roles/bigquery.dataEditor`; configure dataset-level IAM if you need to enforce an access boundary. `msctl ontology load` writes via BigQuery load jobs into temporary staging tables (1-hour expiration) followed by a single multi-statement transaction (`BEGIN TRANSACTION; [DELETE ...]; INSERT ... SELECT; INSERT manifest; COMMIT TRANSACTION;`), so loads and `-replace` updates are all-or-nothing and not subject to BigQuery's 90-minute streaming buffer.

> **Unreleased ontology-grounding update:** adds config-driven ontology profiles with inheritance (`pkg/profiles`, `configs/ontologies/profiles.toml` with `base`, `film`, `trailer_promo`, and a `bundled_only` example profile that uses only bundled Tier 1 vocabularies), `go run ./cmd/msctl profile lint` (pass `-include-tier2` to allow profiles referencing Tier 2 schemes; warns when a profile references external schemes without a bundled `default_source`, and rejects `level = "asset"` as reserved or `method = "enum"` on schemes with `> 500` active concepts), the opt-in `ims_ground_segments` analysis step (running after `generate_shot_embeddings` / `delete_clips` when `[ontology] enabled = true`), and the `media_ds.asset_concepts` BigQuery view joining each asset's latest `(media_id, run_id)` from `media_ds.asset_profile` with `media_ds.segment_concepts` (so a 0-assertion re-run clears older concepts). **Rollout order before setting `[ontology] enabled = true`:** (1) run `terraform apply` so `asset_profile.run_id` and `media_ds.asset_concepts` exist; (2) load the schemes referenced by your profiles—the starter `base`/`film`/`trailer_promo` profiles use IPTC Media Topics and Genre (external Tier 1, CC BY 4.0), so fetch and load them first (`scripts/fetch_taxonomies.sh /tmp/taxonomies`, then `go run ./cmd/msctl ontology load -scheme=iptc_mediatopic -source=/tmp/taxonomies/tier1/iptc/mediatopic.jsonld -project=$PROJECT_ID`, `go run ./cmd/msctl ontology load -scheme=iptc_genre -source=/tmp/taxonomies/tier1/iptc/genre.jsonld -project=$PROJECT_ID`, and `go run ./cmd/msctl ontology load -scheme=all -project=$PROJECT_ID` for the bundled vocabularies; or use the `bundled_only` profile to try grounding without external fetches); (3) because the distroless `media-analysis` container does not copy `configs/ontologies/` into `/app`, upload `catalog.toml` and `profiles.toml` to the config bucket (mounted at `GCP_CONFIG_PREFIX`) and set `[ontology] catalog_path` / `profiles_path` relative to that bucket, or supply `gs://` URIs directly. `include_restricted` defaults to `false` (fail-closed on Tier 2 schemes), `verify_model` defaults to `"critical-flash"` (invoked text-only at temperature `0.0` with `[ontology] verify_thinking_level = "low"` and a 120 s per-call timeout; fallback embedding uses a 60 s per-call timeout), `concurrency` defaults to `6`, and `run_id` is auto-generated per run when empty. Grounding persists `asset_profile`, `segment_concepts`, and `grounding_rejects` atomically via BigQuery NDJSON load jobs into 1-hour staging tables plus a single multi-statement transaction (deleting prior `(media_id, run_id)` rows first when a fixed `run_id` is configured, and writing nothing if all segments fail or the context is cancelled), avoiding the 90-minute streaming buffer. Routing honors an optional `ims_profile_hint` custom metadata key on the analyzed **low-res proxy** GCS object (note: the proxy step does not currently copy custom metadata from the high-res upload object), otherwise maps `media.category` (`movie`/`film` → `film`, `trailer`/`trailer_comp` → `trailer_promo` when duration is unknown or `<= 600` s, else `film` for `>= 1800` s or `base`, `bundled_only` → `bundled_only`, default `base`). `scripts/cleanup_media_file.sh` also removes matching rows from `shot_embeddings`, `asset_profile`, `segment_concepts`, and `grounding_rejects` when those tables exist.

Search only compares vectors produced by the embedding model configured in `configs/.env.toml` (`[embedding_models.multi-lingual]`), because vectors from different models or dimensionalities are not comparable. Release 1.2.0 switches the default from `text-embedding-005` to `gemini-embedding-2` (768 dimensions). After upgrading an existing deployment, **search returns no results for previously processed media until their segments are re-embedded**.

Backfill the missing embeddings with the `reembed` tool (safe to re-run; it only processes segments that have no embedding for the target model, and leaves existing rows untouched):

```bash
# Show how many segments need new embeddings
go run ./tools/reembed -project=$PROJECT_ID -dry-run

# Generate and insert them
go run ./tools/reembed -project=$PROJECT_ID
```

The `-model` and `-output-dimensionality` flags must match `embedding_models.multi-lingual` in `configs/.env.toml` (defaults: `gemini-embedding-2`, `768`). To keep using the previous model instead, set `model = "text-embedding-005"` and remove `output_dimensionality` in that section.
