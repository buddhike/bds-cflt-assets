# Renders the whole configuration against mock providers, so it needs no AWS or
# Confluent account, and checks what the task definition ends up saying.
#
#   terraform init -backend=false && terraform test
#
# It does not prove the demo works in the cloud. It catches a container that lost
# its secret, a port that moved, or an image that would not be pulled.

mock_provider "aws" {
  mock_data "aws_availability_zones" {
    defaults = { names = ["us-east-1a", "us-east-1b", "us-east-1c"] }
  }
  mock_data "aws_caller_identity" {
    defaults = { account_id = "123456789012" }
  }
  mock_data "aws_partition" {
    defaults = { partition = "aws" }
  }
  mock_data "aws_iam_policy_document" {
    defaults = { json = "{\"Version\":\"2012-10-17\",\"Statement\":[]}" }
  }
  mock_resource "aws_secretsmanager_secret" {
    defaults = { arn = "arn:aws:secretsmanager:us-east-1:123456789012:secret:pims-abc123" }
  }
  mock_resource "aws_lb" {
    defaults = {
      arn      = "arn:aws:elasticloadbalancing:us-east-1:123456789012:loadbalancer/app/pims/abc"
      dns_name = "pims-123.us-east-1.elb.amazonaws.com"
    }
  }
  mock_resource "aws_lb_target_group" {
    defaults = { arn = "arn:aws:elasticloadbalancing:us-east-1:123456789012:targetgroup/pims/abc" }
  }
  mock_data "aws_security_group" {
    defaults = { id = "sg-cloudfront" }
  }
  mock_resource "aws_cloudfront_vpc_origin" {
    defaults = { id = "vo-123" }
  }
  mock_resource "aws_cloudfront_distribution" {
    defaults = { domain_name = "d111111abcdef8.cloudfront.net" }
  }
  mock_resource "aws_iam_role" {
    defaults = { arn = "arn:aws:iam::123456789012:role/pims" }
  }
  mock_resource "aws_dynamodb_table" {
    defaults = { arn = "arn:aws:dynamodb:us-east-1:123456789012:table/pims-state" }
  }
}

mock_provider "confluent" {
  mock_data "confluent_organization" {
    defaults = { id = "org-1" }
  }
  mock_data "confluent_schema_registry_cluster" {
    defaults = {
      id            = "lsrc-1"
      api_version   = "srcm/v2"
      kind          = "Cluster"
      rest_endpoint = "https://psrc-1.us-east-1.aws.confluent.cloud"
    }
  }
  mock_resource "confluent_kafka_cluster" {
    defaults = {
      id                 = "lkc-1"
      api_version        = "cmk/v2"
      kind               = "Cluster"
      bootstrap_endpoint = "SASL_SSL://pkc-1.us-east-1.aws.confluent.cloud:9092"
      rest_endpoint      = "https://pkc-1.us-east-1.aws.confluent.cloud:443"
    }
  }
  mock_resource "confluent_service_account" {
    defaults = {
      id          = "sa-1"
      api_version = "iam/v2"
      kind        = "ServiceAccount"
    }
  }
  mock_resource "confluent_environment" {
    defaults = {
      id            = "env-1"
      resource_name = "crn://confluent.cloud/organization=org-1/environment=env-1"
    }
  }
}

mock_provider "random" {
  mock_resource "random_password" {
    defaults = { result = "mockmockmockmockmockmockmockmock" }
  }
}

variables {
  aws_region                 = "us-east-1"
  launchpad_tags             = { "launchpad:managed" = "true", "launchpad:demo" = "pims" }
  confluent_cloud_api_key    = "CCKEY"
  confluent_cloud_api_secret = "ccsecret"
}

# Three different secrets, so a test can tell which of them a value came from. The mock would
# give every random_password the same result.
override_resource {
  target = random_password.access_token
  values = { result = "access00000000000000000000000000" }
}
override_resource {
  target = random_password.shutdown_token
  values = { result = "shutdown000000000000000000000000" }
}
override_resource {
  target = random_password.control_token
  values = { result = "control0000000000000000000000000" }
}

run "task_definition" {
  command = apply

  assert {
    condition     = join(",", sort(keys({ for c in jsondecode(aws_ecs_task_definition.pims.container_definitions) : c.name => c }))) == "connect,duckdb,mysql,pims-server"
    error_message = "the task must run exactly mysql, connect, duckdb and pims-server"
  }

  assert {
    condition     = { for c in jsondecode(aws_ecs_task_definition.pims.container_definitions) : c.name => c }["pims-server"].environment != null && [for e in { for c in jsondecode(aws_ecs_task_definition.pims.container_definitions) : c.name => c }["pims-server"].environment : e.value if e.name == "PIMS_TOPICS"][0] == "appointments,patients,practices,visits"
    error_message = "the topics are the four tables of the schema, practices included"
  }

  assert {
    condition     = { for c in jsondecode(aws_ecs_task_definition.pims.container_definitions) : c.name => c }["pims-server"].portMappings[0].containerPort == 8080 && length(try({ for c in jsondecode(aws_ecs_task_definition.pims.container_definitions) : c.name => c }["connect"].portMappings, [])) == 0
    error_message = "only the app is published; Connect, MySQL and the agent stay inside the task"
  }

  assert {
    condition     = { for c in jsondecode(aws_ecs_task_definition.pims.container_definitions) : c.name => c }["pims-server"].image == "ghcr.io/buddhike/pims-server:latest" && { for c in jsondecode(aws_ecs_task_definition.pims.container_definitions) : c.name => c }["duckdb"].image == "ghcr.io/buddhike/pims-duckdb:latest" && { for c in jsondecode(aws_ecs_task_definition.pims.container_definitions) : c.name => c }["connect"].image == "ghcr.io/buddhike/pims-connect:latest"
    error_message = "images come from the registry and tag variables"
  }

  assert {
    condition     = alltrue([for c in values({ for c in jsondecode(aws_ecs_task_definition.pims.container_definitions) : c.name => c }) : length([for e in try(c.environment, []) : e if can(regex("(?i)secret|password|token|jaas", e.name)) && !can(regex("_TOPIC$", e.name))]) == 0])
    error_message = "a secret is in a plain environment variable; it must come from Secrets Manager"
  }

  assert {
    condition     = alltrue([for c in values({ for c in jsondecode(aws_ecs_task_definition.pims.container_definitions) : c.name => c }) : alltrue([for s in try(c.secrets, []) : startswith(s.valueFrom, "arn:aws:secretsmanager:")])])
    error_message = "every container secret is a Secrets Manager reference"
  }

  assert {
    condition     = { for c in jsondecode(aws_ecs_task_definition.pims.container_definitions) : c.name => c }["mysql"].healthCheck.command[1] == "mysqladmin" && { for c in jsondecode(aws_ecs_task_definition.pims.container_definitions) : c.name => c }["connect"].dependsOn[0].condition == "HEALTHY"
    error_message = "Connect must wait for a healthy MySQL"
  }

  assert {
    condition     = { for c in jsondecode(aws_ecs_task_definition.pims.container_definitions) : c.name => c }["duckdb"].essential == false && { for c in jsondecode(aws_ecs_task_definition.pims.container_definitions) : c.name => c }["mysql"].essential == true && { for c in jsondecode(aws_ecs_task_definition.pims.container_definitions) : c.name => c }["pims-server"].essential == true
    error_message = "losing DuckDB must not restart the task and drop MySQL's data"
  }

  assert {
    condition     = aws_ecs_service.pims.deployment_maximum_percent == 100 && aws_ecs_service.pims.deployment_minimum_healthy_percent == 0 && aws_ecs_service.pims.desired_count == 1
    error_message = "there must never be two tasks at once"
  }

  # With no public key (Launchpad from before signed links, or a demo that did not opt in) the
  # link is what it always was: the access token is in it.
  assert {
    condition     = nonsensitive(output.launchpad_url) == "https://d111111abcdef8.cloudfront.net/?access=access00000000000000000000000000"
    error_message = "with no public key launchpad_url must be an HTTPS address on CloudFront with ?access=<the access token>"
  }

  assert {
    condition     = { for e in { for c in jsondecode(aws_ecs_task_definition.pims.container_definitions) : c.name => c }["pims-server"].environment : e.name => e.value }["PIMS_ACCESS_PUBLIC_KEY"] == ""
    error_message = "with no public key the server must be given an empty one, which is the legacy mode"
  }

  assert {
    condition     = jsondecode(nonsensitive(output.launchpad_shutdown)).url == "https://d111111abcdef8.cloudfront.net/shutdown" && jsondecode(nonsensitive(output.launchpad_shutdown)).token == "shutdown000000000000000000000000"
    error_message = "launchpad_shutdown must give Launchpad an HTTPS address and the shutdown token"
  }

  assert {
    condition     = jsondecode(nonsensitive(output.launchpad_control)).url == "https://d111111abcdef8.cloudfront.net/control" && jsondecode(nonsensitive(output.launchpad_control)).token == "control0000000000000000000000000" && startswith(jsondecode(nonsensitive(output.launchpad_control)).url, "https://")
    error_message = "launchpad_control must give Launchpad an HTTPS address and the control token"
  }

  assert {
    condition = length(toset([
      jsondecode(nonsensitive(output.launchpad_shutdown)).token,
      jsondecode(nonsensitive(output.launchpad_control)).token,
      random_password.access_token.result,
    ])) == 3
    error_message = "the access, shutdown and control tokens must be three different secrets"
  }

  assert {
    condition = (
      !strcontains(nonsensitive(output.launchpad_url), random_password.shutdown_token.result)
      && !strcontains(nonsensitive(output.launchpad_url), random_password.control_token.result)
    )
    error_message = "the shutdown and control tokens must be in no URL"
  }

  assert {
    condition = (
      { for s in { for c in jsondecode(aws_ecs_task_definition.pims.container_definitions) : c.name => c }["pims-server"].secrets : s.name => s.valueFrom }["PIMS_SHUTDOWN_TOKEN"] == "${aws_secretsmanager_secret.pims.arn}:SHUTDOWN_TOKEN::"
      && { for s in { for c in jsondecode(aws_ecs_task_definition.pims.container_definitions) : c.name => c }["pims-server"].secrets : s.name => s.valueFrom }["PIMS_CONTROL_TOKEN"] == "${aws_secretsmanager_secret.pims.arn}:CONTROL_TOKEN::"
      && { for s in { for c in jsondecode(aws_ecs_task_definition.pims.container_definitions) : c.name => c }["pims-server"].secrets : s.name => s.valueFrom }["PIMS_ACCESS_TOKEN"] == "${aws_secretsmanager_secret.pims.arn}:ACCESS_TOKEN::"
    )
    error_message = "the server must take its shutdown, control and access tokens from their own keys of the secret"
  }

  assert {
    condition = (
      jsondecode(aws_secretsmanager_secret_version.pims.secret_string).SHUTDOWN_TOKEN == "shutdown000000000000000000000000"
      && jsondecode(aws_secretsmanager_secret_version.pims.secret_string).CONTROL_TOKEN == "control0000000000000000000000000"
    )
    error_message = "the new tokens belong in the Secrets Manager secret"
  }

  # The simulation's state: one table of the instance, and a role for the task that reaches that
  # table and nothing else.
  assert {
    condition     = aws_dynamodb_table.state.name == "pims-${random_id.suffix.hex}-state" && aws_dynamodb_table.state.hash_key == "id" && aws_dynamodb_table.state.billing_mode == "PAY_PER_REQUEST"
    error_message = "the state table is pims-<suffix>-state, keyed by id, on demand"
  }

  assert {
    condition     = aws_dynamodb_table.state.deletion_protection_enabled == false && length(try(aws_dynamodb_table.state.point_in_time_recovery, [])) == 0
    error_message = "terraform destroy must be able to delete the table: no deletion protection, and no backup of a flag"
  }

  assert {
    condition = (
      jsondecode(aws_iam_role_policy.task_state.policy).Statement[0].Effect == "Allow"
      && join(",", sort(jsondecode(aws_iam_role_policy.task_state.policy).Statement[0].Action)) == "dynamodb:GetItem,dynamodb:UpdateItem"
      && jsondecode(aws_iam_role_policy.task_state.policy).Statement[0].Resource == aws_dynamodb_table.state.arn
      && length(jsondecode(aws_iam_role_policy.task_state.policy).Statement) == 1
    )
    error_message = "the task role may GetItem and UpdateItem (the two calls the server makes) on the state table's ARN, and nothing else"
  }

  # The credential can touch the one item the server uses (simstate.ItemID), and no other.
  assert {
    condition     = jsondecode(aws_iam_role_policy.task_state.policy).Statement[0].Condition["ForAllValues:StringEquals"]["dynamodb:LeadingKeys"] == ["simulation"]
    error_message = "the task role must be limited to the one item, key simulation, with dynamodb:LeadingKeys"
  }

  # Setting a public key is what moves an instance from legacy to signed, and it regenerates the
  # access token, which an old legacy link would otherwise still be able to sign cookies with. In
  # the legacy mode there are no keepers, so a plain update keeps the token it had.
  assert {
    condition     = random_password.access_token.keepers == null
    error_message = "with no public key the access token has no keepers: a legacy instance must keep its token across an update"
  }

  assert {
    condition     = aws_ecs_task_definition.pims.task_role_arn == aws_iam_role.task.arn
    error_message = "the task must run as the task role, which holds the state table's permissions"
  }

  assert {
    condition     = { for e in { for c in jsondecode(aws_ecs_task_definition.pims.container_definitions) : c.name => c }["pims-server"].environment : e.name => e.value }["PIMS_STATE_TABLE"] == aws_dynamodb_table.state.name
    error_message = "the server is told its state table's name"
  }

  assert {
    condition     = { for e in { for c in jsondecode(aws_ecs_task_definition.pims.container_definitions) : c.name => c }["pims-server"].environment : e.name => e.value }["PIMS_SCHEMA_REGISTRY_CLUSTER_ID"] == "lsrc-1" && { for e in { for c in jsondecode(aws_ecs_task_definition.pims.container_definitions) : c.name => c }["pims-server"].environment : e.name => e.value }["PIMS_LAUNCHPAD_AUD"] == "pims/default"
    error_message = "the server is told the Schema Registry cluster id (for the console links) and the audience of its links"
  }

  assert {
    condition     = aws_lb.pims.internal && aws_cloudfront_distribution.pims.default_cache_behavior[0].viewer_protocol_policy == "redirect-to-https"
    error_message = "the load balancer must be internal and viewers must be sent to HTTPS"
  }
}

run "images_follow_the_commit" {
  command = apply

  variables {
    launchpad_ref = "0123456789abcdef0123456789abcdef01234567"
  }

  assert {
    condition = alltrue([
      for c in jsondecode(aws_ecs_task_definition.pims.container_definitions) :
      c.name == "mysql" || endswith(c.image, ":0123456789abcdef0123456789abcdef01234567")
    ])
    error_message = "the three images are the ones of the commit Launchpad downloaded"
  }
}

run "private_registry" {
  command = apply

  variables {
    registry_credentials_secret_arn = "arn:aws:secretsmanager:us-east-1:123456789012:secret:ghcr-xyz"
  }

  assert {
    condition = alltrue([
      for c in jsondecode(aws_ecs_task_definition.pims.container_definitions) :
      c.name == "mysql" || c.repositoryCredentials.credentialsParameter == "arn:aws:secretsmanager:us-east-1:123456789012:secret:ghcr-xyz"
    ])
    error_message = "private images need the registry credentials, and the public MySQL image must not get them"
  }
}

# With a public key (Launchpad passes one to a demo that declares the variable) the link is signed
# by Launchpad, so the URL it reads here has no token, and the server is given the key and the
# audience of this instance.
run "signed_links" {
  command = apply

  variables {
    launchpad_access_public_key = "MFkwEwYHKoZIzj0CAQYIKoZIzj0DAQcDQgAEGki3yJR4hjLadhpnXs8fNyGrt/GetNZUaR+WVkNVpBugNgaLlSKF1lcuUckO1fveCGvOJ7sa30WCabFjTiZNyQ=="
    launchpad_demo_id           = "pims"
    launchpad_instance_id       = "3f9a1c"
  }

  assert {
    condition     = nonsensitive(output.launchpad_url) == "https://d111111abcdef8.cloudfront.net/"
    error_message = "with a public key launchpad_url must be the bare HTTPS address: the link is signed by Launchpad, and no token is in it"
  }

  assert {
    condition     = !strcontains(nonsensitive(output.launchpad_url), "access")
    error_message = "no access token, and no ?access=, in a signed instance's URL"
  }

  assert {
    condition = (
      { for e in { for c in jsondecode(aws_ecs_task_definition.pims.container_definitions) : c.name => c }["pims-server"].environment : e.name => e.value }["PIMS_ACCESS_PUBLIC_KEY"] == var.launchpad_access_public_key
      && { for e in { for c in jsondecode(aws_ecs_task_definition.pims.container_definitions) : c.name => c }["pims-server"].environment : e.name => e.value }["PIMS_LAUNCHPAD_AUD"] == "pims/3f9a1c"
    )
    error_message = "the server is given the public key and the audience <demo id>/<instance id>"
  }

  assert {
    condition     = random_password.access_token.keepers["signed"] == "true"
    error_message = "a public key must be a keeper of the access token, so moving to signed links regenerates it"
  }

  # The hooks do not change with the mode.
  assert {
    condition     = jsondecode(nonsensitive(output.launchpad_shutdown)).token == "shutdown000000000000000000000000" && jsondecode(nonsensitive(output.launchpad_control)).token == "control0000000000000000000000000"
    error_message = "the hooks keep their own tokens in the signed mode"
  }
}

run "a_public_key_must_be_base64" {
  command = plan

  variables {
    launchpad_access_public_key = "***not base64***"
  }

  expect_failures = [var.launchpad_access_public_key]
}
