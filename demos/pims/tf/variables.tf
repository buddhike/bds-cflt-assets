# The first seven are Launchpad's interface. See demos/launchpad/README.md and docs/specs/launchpad.md.

variable "aws_region" {
  description = "Region for the ECS service and the Confluent Cloud cluster. Set by Launchpad."
  type        = string
}

variable "launchpad_tags" {
  description = "Tags for every resource that takes them. Set by Launchpad."
  type        = map(string)
}

variable "launchpad_demo_id" {
  description = "The demo's directory name. Set by Launchpad."
  type        = string
  default     = "pims"
}

variable "launchpad_instance_id" {
  description = "The instance id: default, or 6 hex characters. Set by Launchpad. With the demo id it is the audience a signed link must name."
  type        = string
  default     = "default"
}

variable "launchpad_access_public_key" {
  description = "The public key that verifies signed access links: the base64 of a DER SubjectPublicKeyInfo, ECDSA P-256. Set by Launchpad, which declares it opts in to links that expire. Empty is the legacy mode: the link carries the access token, as before, and launchpad_url has it in."
  type        = string
  default     = ""

  validation {
    # A DER key is not UTF-8, so base64decode() would refuse it: check the alphabet and the padding.
    condition     = var.launchpad_access_public_key == "" || (can(regex("^[A-Za-z0-9+/]+={0,2}$", var.launchpad_access_public_key)) && length(var.launchpad_access_public_key) % 4 == 0)
    error_message = "launchpad_access_public_key must be empty or the standard base64 of a DER public key. A key the server cannot read stops it starting, and never falls back to the token."
  }
}

variable "confluent_cloud_api_key" {
  description = "The launching user's Confluent Cloud API key. Set by Launchpad."
  type        = string
  sensitive   = true
}

variable "confluent_cloud_api_secret" {
  description = "The launching user's Confluent Cloud API secret. Set by Launchpad."
  type        = string
  sensitive   = true
}

variable "image_registry" {
  description = "Where the pims-server, pims-duckdb and pims-connect images are, without a trailing slash. Published by .github/workflows/pims-images.yml."
  type        = string
  default     = "ghcr.io/buddhike"
}

variable "image_tag" {
  description = "Tag of the three images. Leave it null to deploy the commit Launchpad downloaded the demo at (launchpad_ref), or latest outside Launchpad. The workflow publishes a commit SHA, a branch name and latest."
  type        = string
  default     = null
}

variable "launchpad_ref" {
  description = "The commit SHA Launchpad downloaded the demo at. Set by Launchpad. It is the image tag, so an update starts the images of its own commit: a tag that never changes (latest) leaves the task definition as it was, and ECS keeps the old task."
  type        = string
  default     = ""
}

variable "registry_credentials_secret_arn" {
  description = "ARN of a Secrets Manager secret with the username and password for the image registry, if its packages are private. Leave null for public packages."
  type        = string
  default     = null
}

variable "task_cpu" {
  description = "Fargate CPU units for the task that runs all four containers."
  type        = number
  default     = 2048
}

variable "task_memory" {
  description = "Fargate memory in MiB. MySQL, a Kafka Connect JVM, DuckDB (2 GB query limit) and the app share it."
  type        = number
  default     = 8192
}

variable "partitions" {
  description = "Partitions per CDC topic."
  type        = number
  default     = 1
}
