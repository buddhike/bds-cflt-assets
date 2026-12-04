# Renders the whole configuration against mock providers, so it needs no AWS or
# Confluent account, and checks what the task definition and the Flink statements end up
# saying.
#
#   terraform init -backend=false && terraform test
#
# It does not prove the demo works in the cloud. It catches a container that lost its
# secret, a port that moved, an image that would not be pulled, or a Flink statement that
# no longer waits for the table it reads.

mock_provider "aws" {
  mock_data "aws_availability_zones" {
    defaults = { names = ["us-east-1a", "us-east-1b", "us-east-1c"] }
  }
  mock_data "aws_partition" {
    defaults = { partition = "aws" }
  }
  mock_data "aws_iam_policy_document" {
    defaults = { json = "{\"Version\":\"2012-10-17\",\"Statement\":[]}" }
  }
  mock_resource "aws_secretsmanager_secret" {
    defaults = { arn = "arn:aws:secretsmanager:us-east-1:123456789012:secret:demo-abc123" }
  }
  mock_resource "aws_lb" {
    defaults = {
      arn      = "arn:aws:elasticloadbalancing:us-east-1:123456789012:loadbalancer/app/demo/abc"
      dns_name = "demo-123.us-east-1.elb.amazonaws.com"
    }
  }
  mock_resource "aws_lb_target_group" {
    defaults = { arn = "arn:aws:elasticloadbalancing:us-east-1:123456789012:targetgroup/demo/abc" }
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
    defaults = { arn = "arn:aws:iam::123456789012:role/demo" }
  }
  mock_resource "aws_dynamodb_table" {
    defaults = { arn = "arn:aws:dynamodb:us-east-1:123456789012:table/demo-state" }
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
  mock_data "confluent_flink_region" {
    defaults = {
      id            = "aws.us-east-1"
      api_version   = "fcpm/v2"
      kind          = "Region"
      rest_endpoint = "https://flink.us-east-1.aws.confluent.cloud"
    }
  }
  mock_resource "confluent_kafka_cluster" {
    defaults = {
      id                 = "lkc-1"
      api_version        = "cmk/v2"
      kind               = "Cluster"
      bootstrap_endpoint = "SASL_SSL://pkc-1.us-east-1.aws.confluent.cloud:9092"
      rest_endpoint      = "https://pkc-1.us-east-1.aws.confluent.cloud:443"
      rbac_crn           = "crn://confluent.cloud/organization=org-1/environment=env-1/cloud-cluster=lkc-1"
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
  mock_resource "confluent_flink_compute_pool" {
    defaults = { id = "lfcp-1" }
  }
}

mock_provider "random" {
  mock_resource "random_password" {
    defaults = { result = "mockmockmockmockmockmockmockmock" }
  }
  mock_resource "random_id" {
    defaults = { hex = "ab12cd" }
  }
}

mock_provider "time" {}

# The jar is downloaded from a GitHub release. The mock stands for a published one: a zip
# (it starts with "PK") of a plausible size.
mock_provider "http" {
  mock_data "http" {
    defaults = {
      status_code          = 200
      response_body_base64 = "UEsDBHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eA=="
    }
  }
}

mock_provider "local" {}

# These two have values of their own in every run, so a test can tell them from the resources
# they must not be mixed up with: the mocks give every random_password and every role the same
# value. (A run's own override_resource would not do: the runs share state, and a resource made
# by an earlier run is not made again.)
override_resource {
  target = random_password.control_token
  values = { result = "controlcontrolcontrolcontrolcontrol" }
}

override_resource {
  target = aws_iam_role.task
  values = { arn = "arn:aws:iam::123456789012:role/demo-task" }
}

variables {
  aws_region                 = "us-east-1"
  launchpad_tags             = { "launchpad:managed" = "true", "launchpad:demo" = "automated-api-diagnosis" }
  confluent_cloud_api_key    = "CCKEY"
  confluent_cloud_api_secret = "ccsecret"
}

run "task_definition" {
  command = apply

  assert {
    condition     = length(jsondecode(aws_ecs_task_definition.demo.container_definitions)) == 1 && jsondecode(aws_ecs_task_definition.demo.container_definitions)[0].name == "app"
    error_message = "the task must run exactly the app"
  }

  assert {
    condition     = jsondecode(aws_ecs_task_definition.demo.container_definitions)[0].portMappings[0].containerPort == 8080
    error_message = "the load balancer reaches the app on 8080"
  }

  assert {
    condition     = jsondecode(aws_ecs_task_definition.demo.container_definitions)[0].image == "ghcr.io/buddhike/automated-api-diagnosis:latest"
    error_message = "the image comes from the registry and tag variables"
  }

  # The access public key is the one name that ends in "key" and is not a secret: it is a public key.
  assert {
    condition     = length([for e in jsondecode(aws_ecs_task_definition.demo.container_definitions)[0].environment : e if can(regex("(?i)secret|password|token|key$", e.name)) && e.name != "APIDIAG_ACCESS_PUBLIC_KEY"]) == 0
    error_message = "a secret is in a plain environment variable; it must come from Secrets Manager"
  }

  assert {
    condition     = length(jsondecode(aws_ecs_task_definition.demo.container_definitions)[0].secrets) == 6 && alltrue([for s in jsondecode(aws_ecs_task_definition.demo.container_definitions)[0].secrets : startswith(s.valueFrom, "arn:aws:secretsmanager:")])
    error_message = "every container secret is a Secrets Manager reference"
  }

  assert {
    condition     = { for e in jsondecode(aws_ecs_task_definition.demo.container_definitions)[0].environment : e.name => e.value }["APIDIAG_AI_REPORTS"] == "true"
    error_message = "the agent is always deployed, so the app is told there is one"
  }

  assert {
    condition     = aws_ecs_service.demo.deployment_maximum_percent == 100 && aws_ecs_service.demo.deployment_minimum_healthy_percent == 0 && aws_ecs_service.demo.desired_count == 1
    error_message = "there must never be two tasks at once: two simulators would double the traffic"
  }

  # No signing key: what an older Launchpad leaves, and exactly the link this demo always had.
  assert {
    condition     = startswith(nonsensitive(output.launchpad_url), "https://d111111abcdef8.cloudfront.net/?access=") && length(nonsensitive(random_password.access_token.result)) >= 24
    error_message = "launchpad_url must be an HTTPS address on CloudFront, with an access token"
  }

  assert {
    condition     = { for e in jsondecode(aws_ecs_task_definition.demo.container_definitions)[0].environment : e.name => e.value }["APIDIAG_ACCESS_PUBLIC_KEY"] == ""
    error_message = "with no signing key the app is told none, which keeps the link that carries the token"
  }

  assert {
    condition     = random_password.access_token.keepers == null
    error_message = "a legacy instance has no keepers: adding them to a password that exists would replace it, and rotate every legacy token on its first update"
  }

  assert {
    condition     = aws_lb.demo.internal && aws_cloudfront_distribution.demo.default_cache_behavior[0].viewer_protocol_policy == "redirect-to-https"
    error_message = "the load balancer must be internal and viewers must be sent to HTTPS"
  }
}

# A Launchpad that signs links passes its public key. The address then carries no token, and the
# app is given the key and the audience <demo id>/<instance id> to verify links against.
run "signed_links" {
  command = apply

  variables {
    launchpad_access_public_key = "MFkwEwYHKoZIzj0CAQYIKoZIzj0DAQcDQgAEGki3yJR4hjLadhpnXs8fNyGrt/GetNZUaR+WVkNVpBugNgaLlSKF1lcuUckO1fveCGvOJ7sa30WCabFjTiZNyQ=="
    launchpad_instance_id       = "3f9a1c"
  }

  assert {
    condition     = nonsensitive(output.launchpad_url) == "https://d111111abcdef8.cloudfront.net/"
    error_message = "with a signing key launchpad_url is the bare address: Launchpad adds the signed link, and the access token is in no URL"
  }

  assert {
    condition     = !strcontains(nonsensitive(output.launchpad_url), nonsensitive(random_password.access_token.result)) && !strcontains(nonsensitive(output.launchpad_url), "access")
    error_message = "the access token must not be in launchpad_url"
  }

  assert {
    condition     = { for e in jsondecode(aws_ecs_task_definition.demo.container_definitions)[0].environment : e.name => e.value }["APIDIAG_ACCESS_PUBLIC_KEY"] == var.launchpad_access_public_key
    error_message = "the app must be given the key that verifies the links"
  }

  assert {
    condition     = { for e in jsondecode(aws_ecs_task_definition.demo.container_definitions)[0].environment : e.name => e.value }["APIDIAG_LAUNCHPAD_AUD"] == "automated-api-diagnosis/3f9a1c"
    error_message = "the audience of a link is <demo id>/<instance id>"
  }

  # The run before this one was legacy. Moving to signed links gives the token keepers, so Terraform
  # replaces it: the legacy URL's token must not stay good as the cookie's key.
  assert {
    condition     = random_password.access_token.keepers["signed"] == "true"
    error_message = "the access token is tied to the link mode, and must change when an instance moves to signed links"
  }
}

# And back: a key that is withdrawn takes the keepers away, which replaces the token again.
run "back_to_legacy_links" {
  command = apply

  assert {
    condition     = random_password.access_token.keepers == null && startswith(nonsensitive(output.launchpad_url), "https://d111111abcdef8.cloudfront.net/?access=")
    error_message = "with the key gone the instance is legacy again: no keepers, and the link carries the token"
  }
}

# A key that is not base64 fails at plan time, not in a task that crash-loops on it.
run "a_key_that_is_not_base64_is_refused" {
  command = plan

  variables {
    launchpad_access_public_key = "this is not base64!"
  }

  expect_failures = [var.launchpad_access_public_key]
}

run "a_key_of_the_wrong_length_is_refused" {
  command = plan

  variables {
    launchpad_access_public_key = "MFkwEwYHKoZIzj0CAQYIKoZIzj0DAQcDQgAEGki3yJR4hjLadhpnXs8fNyGrt/GetNZUaR+WVkNVpBugNgaLlSKF1lcuUckO1fveCGvOJ7sa30WCabFjTiZNyQ="
  }

  expect_failures = [var.launchpad_access_public_key]
}

# Launchpad's control hook: its own token, an https URL, and the output is sensitive.
run "control_hook" {
  command = apply

  assert {
    condition     = jsondecode(nonsensitive(output.launchpad_control)).url == "https://d111111abcdef8.cloudfront.net/control" && startswith(jsondecode(nonsensitive(output.launchpad_control)).url, "https://")
    error_message = "launchpad_control must hold the https URL of POST /control"
  }

  assert {
    condition     = jsondecode(nonsensitive(output.launchpad_control)).token == "controlcontrolcontrolcontrolcontrol" && jsondecode(nonsensitive(output.launchpad_control)).token != nonsensitive(random_password.access_token.result)
    error_message = "the control hook's token is the demo's own control_token, never the access token"
  }

  assert {
    condition     = toset(keys(jsondecode(nonsensitive(output.launchpad_control)))) == toset(["token", "url"])
    error_message = "launchpad_control is {url, token} and nothing else"
  }

  assert {
    condition     = !strcontains(nonsensitive(output.launchpad_url), "controlcontrol")
    error_message = "the control token must not be in launchpad_url"
  }

  # The server gets it as a container secret, and the secret holds both tokens apart.
  assert {
    condition     = { for s in jsondecode(aws_ecs_task_definition.demo.container_definitions)[0].secrets : s.name => s.valueFrom }["APIDIAG_CONTROL_TOKEN"] != { for s in jsondecode(aws_ecs_task_definition.demo.container_definitions)[0].secrets : s.name => s.valueFrom }["APIDIAG_ACCESS_TOKEN"] && endswith({ for s in jsondecode(aws_ecs_task_definition.demo.container_definitions)[0].secrets : s.name => s.valueFrom }["APIDIAG_CONTROL_TOKEN"], ":CONTROL_TOKEN::")
    error_message = "APIDIAG_CONTROL_TOKEN comes from the secret's CONTROL_TOKEN, not from the access token"
  }

  assert {
    condition     = jsondecode(nonsensitive(aws_secretsmanager_secret_version.demo.secret_string)).CONTROL_TOKEN == "controlcontrolcontrolcontrolcontrol" && jsondecode(nonsensitive(aws_secretsmanager_secret_version.demo.secret_string)).CONTROL_TOKEN != jsondecode(nonsensitive(aws_secretsmanager_secret_version.demo.secret_string)).ACCESS_TOKEN
    error_message = "the secret holds the control token next to, and different from, the access token"
  }

  assert {
    condition     = alltrue([for e in jsondecode(aws_ecs_task_definition.demo.container_definitions)[0].environment : !strcontains(e.value, "controlcontrolcontrol")])
    error_message = "the control token is in a plain environment variable"
  }
}

# The state table, and the task role that reaches it and nothing else.
run "state_table_and_task_role" {
  command = apply

  assert {
    condition     = aws_dynamodb_table.state.name == "automated-api-diagnosis-ab12cd-state" && aws_dynamodb_table.state.billing_mode == "PAY_PER_REQUEST" && aws_dynamodb_table.state.hash_key == "id"
    error_message = "the table is on demand, keyed by id, and named with the instance's suffix"
  }

  assert {
    condition     = aws_dynamodb_table.state.deletion_protection_enabled == false
    error_message = "the table must be destroyable with the demo"
  }

  assert {
    condition     = { for e in jsondecode(aws_ecs_task_definition.demo.container_definitions)[0].environment : e.name => e.value }["APIDIAG_STATE_TABLE"] == aws_dynamodb_table.state.name
    error_message = "the app is told the table's name"
  }

  assert {
    condition     = aws_ecs_task_definition.demo.task_role_arn == "arn:aws:iam::123456789012:role/demo-task" && aws_ecs_task_definition.demo.task_role_arn != aws_ecs_task_definition.demo.execution_role_arn
    error_message = "the task has its own role, not the execution role"
  }

  assert {
    condition     = aws_iam_role_policy.task_state.role == aws_iam_role.task.id && length(jsondecode(aws_iam_role_policy.task_state.policy).Statement) == 1
    error_message = "the task role has one statement"
  }

  assert {
    condition     = jsondecode(aws_iam_role_policy.task_state.policy).Statement[0].Effect == "Allow" && toset(jsondecode(aws_iam_role_policy.task_state.policy).Statement[0].Action) == toset(["dynamodb:UpdateItem"])
    error_message = "the task role allows UpdateItem, the only call the code makes, and no other action"
  }

  assert {
    condition     = jsondecode(aws_iam_role_policy.task_state.policy).Statement[0].Resource == aws_dynamodb_table.state.arn
    error_message = "the task role is limited to the one table's ARN"
  }

  assert {
    condition     = toset(jsondecode(aws_iam_role_policy.task_state.policy).Statement[0].Condition["ForAllValues:StringEquals"]["dynamodb:LeadingKeys"]) == toset(["simulation"]) && length(keys(jsondecode(aws_iam_role_policy.task_state.policy).Statement[0].Condition)) == 1 && length(keys(jsondecode(aws_iam_role_policy.task_state.policy).Statement[0].Condition["ForAllValues:StringEquals"])) == 1
    error_message = "the task role may touch only the item whose key is simulation"
  }
}

# The Resources page's names come from the Terraform resources, not from a pattern the server knows.
run "resource_names_for_the_resources_page" {
  command = apply

  assert {
    condition     = { for e in jsondecode(aws_ecs_task_definition.demo.container_definitions)[0].environment : e.name => e.value }["APIDIAG_FLINK_COMPUTE_POOL_ID"] == confluent_flink_compute_pool.demo.id
    error_message = "the app is told the compute pool's id"
  }

  assert {
    condition = jsondecode({ for e in jsondecode(aws_ecs_task_definition.demo.container_definitions)[0].environment : e.name => e.value }["APIDIAG_RESOURCE_NAMES"]) == {
      alter_watermark         = confluent_flink_statement.alter_watermark.statement_name
      create_unhealthy_events = confluent_flink_statement.create_unhealthy_events.statement_name
      detect_anomalies        = confluent_flink_statement.detect_anomalies.statement_name
      create_anomalies        = confluent_flink_statement.create_anomalies.statement_name
      create_anomaly_reports  = confluent_flink_statement.create_anomaly_reports.statement_name
      emit_after_gap          = confluent_flink_statement.emit_after_gap.statement_name
      ai_model                = confluent_flink_statement.ai_model.statement_name
      ai_agent                = confluent_flink_statement.ai_agent.statement_name
      ai_reports              = confluent_flink_statement.ai_reports.statement_name
      bedrock_connection      = confluent_flink_connection.bedrock.display_name
      emit_after_gap_artifact = confluent_flink_artifact.emit_after_gap.display_name
    }
    error_message = "the app's names are the names of the Terraform resources"
  }

  assert {
    condition     = jsondecode({ for e in jsondecode(aws_ecs_task_definition.demo.container_definitions)[0].environment : e.name => e.value }["APIDIAG_RESOURCE_NAMES"]).detect_anomalies == "automated-api-diagnosis-ab12cd-detect-anomalies"
    error_message = "a statement's name is the one Flink knows it by"
  }
}

run "flink_statements" {
  command = apply

  assert {
    condition     = confluent_flink_statement.detect_anomalies.properties["sql.tables.scan.startup.mode"] == "earliest-offset"
    error_message = "the detector must learn from everything the simulator has sent"
  }

  assert {
    condition     = confluent_flink_statement.alter_watermark.properties["sql.current-database"] == confluent_kafka_cluster.demo.display_name && confluent_flink_statement.alter_watermark.properties["sql.current-catalog"] == confluent_environment.demo.display_name
    error_message = "unqualified table names must resolve in the demo's environment and cluster"
  }

  assert {
    condition     = length(confluent_flink_statement.alter_watermark.statement) > 0 && length(confluent_flink_statement.detect_anomalies.statement) > 0
    error_message = "the statements are read from tf/flink/"
  }

  assert {
    condition     = confluent_flink_compute_pool.demo.max_cfu == 10
    error_message = "the pool's default size"
  }
}

run "ai_agent" {
  command = apply

  # The Bedrock key is made here and may do one thing.
  assert {
    condition     = one(data.aws_iam_policy_document.invoke_model.statement).actions == toset(["bedrock:InvokeModel"]) && one(data.aws_iam_policy_document.invoke_model.statement).resources == toset(["arn:aws:bedrock:ap-southeast-2::foundation-model/openai.gpt-oss-120b-1:0"])
    error_message = "the Flink user may invoke the one model and nothing else"
  }

  assert {
    condition     = confluent_flink_connection.bedrock.type == "BEDROCK" && confluent_flink_connection.bedrock.endpoint == "https://bedrock-runtime.ap-southeast-2.amazonaws.com/model/openai.gpt-oss-120b-1:0/invoke"
    error_message = "the connection must call the model in the Bedrock region, not the demo's"
  }

  assert {
    condition     = confluent_flink_connection.bedrock.aws_access_key == aws_iam_access_key.flink_llm.id
    error_message = "the connection uses the key Terraform made"
  }

  # No statement may carry a credential: the key reaches Confluent only through the connection.
  assert {
    condition = alltrue([for st in [
      confluent_flink_statement.ai_model, confluent_flink_statement.ai_agent, confluent_flink_statement.ai_reports,
      confluent_flink_statement.emit_after_gap, confluent_flink_statement.create_anomalies,
    ] : !strcontains(st.statement, aws_iam_access_key.flink_llm.id) && !strcontains(st.statement, aws_iam_access_key.flink_llm.secret)])
    error_message = "a Flink statement contains the Bedrock key"
  }

  assert {
    condition     = strcontains(confluent_flink_statement.ai_model.statement, "'bedrock.connection' = 'automated-api-diagnosis-ab12cd-bedrock'")
    error_message = "the model must use the connection Terraform made"
  }

  assert {
    condition     = strcontains(confluent_flink_statement.emit_after_gap.statement, "confluent-artifact://${confluent_flink_artifact.emit_after_gap.id}")
    error_message = "the function must be registered from the artifact Terraform uploaded"
  }
}

run "emit_after_gap_jar" {
  command = apply

  # The tag is a hash of the function's source, so nothing committed has to name a jar.
  assert {
    condition     = can(regex("^https://github\\.com/buddhike/bds-cflt-assets/releases/download/emit-after-gap-[0-9a-f]{16}/emit-after-gap\\.jar$", data.http.emit_after_gap_jar.url))
    error_message = "the jar comes from the release named by the source hash"
  }

  assert {
    condition     = confluent_flink_artifact.emit_after_gap.artifact_file == local_file.emit_after_gap_jar.filename
    error_message = "the artifact is the downloaded jar"
  }
}

run "emit_after_gap_jar_not_published_yet" {
  command = plan

  override_data {
    target = data.http.emit_after_gap_jar
    values = {
      status_code          = 404
      response_body_base64 = "Tm90IEZvdW5k"
    }
  }

  # A launch ahead of the release workflow must fail with a message that says what to do,
  # not upload a "Not Found" page as a jar.
  expect_failures = [local_file.emit_after_gap_jar]
}

run "emit_after_gap_download_is_not_a_jar" {
  command = plan

  override_data {
    target = data.http.emit_after_gap_jar
    values = {
      status_code          = 200
      response_body_base64 = "PGh0bWw+Y2FwdGl2ZSBwb3J0YWw8L2h0bWw+"
    }
  }

  expect_failures = [local_file.emit_after_gap_jar]
}

run "bedrock_region_and_model" {
  command = apply

  variables {
    bedrock_region   = "us-west-2"
    bedrock_model_id = "openai.gpt-oss-20b-1:0"
  }

  assert {
    condition     = one(data.aws_iam_policy_document.invoke_model.statement).resources == toset(["arn:aws:bedrock:us-west-2::foundation-model/openai.gpt-oss-20b-1:0"]) && startswith(confluent_flink_connection.bedrock.endpoint, "https://bedrock-runtime.us-west-2.amazonaws.com/model/openai.gpt-oss-20b-1:0/")
    error_message = "the policy and the connection must follow the model and region variables"
  }
}

run "image_follows_the_commit" {
  command = apply

  variables {
    launchpad_ref = "0123456789abcdef0123456789abcdef01234567"
  }

  assert {
    condition     = jsondecode(aws_ecs_task_definition.demo.container_definitions)[0].image == "ghcr.io/buddhike/automated-api-diagnosis:0123456789abcdef0123456789abcdef01234567"
    error_message = "the image is the one of the commit Launchpad downloaded"
  }
}

run "image_tag_overrides_the_commit" {
  command = apply

  variables {
    launchpad_ref = "0123456789abcdef0123456789abcdef01234567"
    image_tag     = "main"
  }

  assert {
    condition     = jsondecode(aws_ecs_task_definition.demo.container_definitions)[0].image == "ghcr.io/buddhike/automated-api-diagnosis:main"
    error_message = "an explicit image_tag wins"
  }
}

run "private_registry" {
  command = apply

  variables {
    registry_credentials_secret_arn = "arn:aws:secretsmanager:us-east-1:123456789012:secret:ghcr-xyz"
  }

  assert {
    condition     = jsondecode(aws_ecs_task_definition.demo.container_definitions)[0].repositoryCredentials.credentialsParameter == "arn:aws:secretsmanager:us-east-1:123456789012:secret:ghcr-xyz"
    error_message = "a private image needs the registry credentials"
  }
}
