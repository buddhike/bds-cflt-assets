# One Fargate task runs the app: the simulator, the monitor and the UI, in one Go binary.
# The load balancer reaches its port 8080, and nothing else does.

data "aws_partition" "current" {}

locals {
  image_tag  = coalesce(var.image_tag, var.launchpad_ref, "latest")
  secret_arn = aws_secretsmanager_secret.demo.arn
  # A secret's JSON key as a container secret: <arn>:<key>::
  from_secret = { for k in [
    "ACCESS_TOKEN", "CONTROL_TOKEN", "KAFKA_API_KEY", "KAFKA_API_SECRET", "SCHEMA_REGISTRY_KEY", "SCHEMA_REGISTRY_SECRET",
  ] : k => "${local.secret_arn}:${k}::" }

  # A private package needs the registry's credentials.
  registry_auth = var.registry_credentials_secret_arn == null ? {} : {
    repositoryCredentials = { credentialsParameter = var.registry_credentials_secret_arn }
  }

  # The names the Resources page shows, from the Terraform resources themselves, so the server never
  # rebuilds a name from the pattern Terraform happens to use. The keys are the server's
  # (internal/server/consolelinks.go) and contract_test.go keeps the two lists the same.
  # Naming a statement here makes the task definition wait for it, so the service is created after
  # the whole Flink chain, not beside it.
  resource_names = {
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

  # The contract in docs/specs/launchpad.md.
  app_env = [
    { name = "APIDIAG_AWS_REGION", value = var.aws_region },
    { name = "APIDIAG_DEMO_NAME", value = local.name },
    { name = "APIDIAG_ENVIRONMENT_ID", value = confluent_environment.demo.id },
    { name = "APIDIAG_KAFKA_CLUSTER_ID", value = confluent_kafka_cluster.demo.id },
    { name = "APIDIAG_KAFKA_BOOTSTRAP", value = replace(confluent_kafka_cluster.demo.bootstrap_endpoint, "SASL_SSL://", "") },
    { name = "APIDIAG_SCHEMA_REGISTRY_URL", value = data.confluent_schema_registry_cluster.demo.rest_endpoint },
    { name = "APIDIAG_TOPIC", value = local.topic },
    { name = "APIDIAG_AI_REPORTS", value = "true" },
    { name = "APIDIAG_STATE_TABLE", value = aws_dynamodb_table.state.name },
    # Empty keeps the link that carries the access token. A key makes links signed only.
    { name = "APIDIAG_ACCESS_PUBLIC_KEY", value = var.launchpad_access_public_key },
    { name = "APIDIAG_LAUNCHPAD_AUD", value = "${var.launchpad_demo_id}/${var.launchpad_instance_id}" },
    { name = "APIDIAG_FLINK_COMPUTE_POOL_ID", value = confluent_flink_compute_pool.demo.id },
    { name = "APIDIAG_RESOURCE_NAMES", value = jsonencode(local.resource_names) },
  ]
  app_secrets = [
    { name = "APIDIAG_ACCESS_TOKEN", valueFrom = local.from_secret["ACCESS_TOKEN"] },
    { name = "APIDIAG_CONTROL_TOKEN", valueFrom = local.from_secret["CONTROL_TOKEN"] },
    { name = "APIDIAG_KAFKA_API_KEY", valueFrom = local.from_secret["KAFKA_API_KEY"] },
    { name = "APIDIAG_KAFKA_API_SECRET", valueFrom = local.from_secret["KAFKA_API_SECRET"] },
    { name = "APIDIAG_SCHEMA_REGISTRY_API_KEY", valueFrom = local.from_secret["SCHEMA_REGISTRY_KEY"] },
    { name = "APIDIAG_SCHEMA_REGISTRY_API_SECRET", valueFrom = local.from_secret["SCHEMA_REGISTRY_SECRET"] },
  ]
}

resource "aws_cloudwatch_log_group" "demo" {
  name              = "/${var.launchpad_demo_id}/${local.name}"
  retention_in_days = 14
}

data "aws_iam_policy_document" "ecs_tasks_assume" {
  statement {
    actions = ["sts:AssumeRole"]
    principals {
      type        = "Service"
      identifiers = ["ecs-tasks.amazonaws.com"]
    }
  }
}

# The execution role is ECS's own: it pulls the image and injects the secrets. The app has a
# role of its own (aws_iam_role.task, below) that reaches one table and nothing else.
resource "aws_iam_role" "execution" {
  name               = "${local.name}-execution"
  assume_role_policy = data.aws_iam_policy_document.ecs_tasks_assume.json
}

resource "aws_iam_role_policy_attachment" "execution" {
  role       = aws_iam_role.execution.name
  policy_arn = "arn:${data.aws_partition.current.partition}:iam::aws:policy/service-role/AmazonECSTaskExecutionRolePolicy"
}

data "aws_iam_policy_document" "execution_secrets" {
  statement {
    actions   = ["secretsmanager:GetSecretValue"]
    resources = compact([local.secret_arn, var.registry_credentials_secret_arn])
  }
}

resource "aws_iam_role_policy" "execution_secrets" {
  name   = "secrets"
  role   = aws_iam_role.execution.id
  policy = data.aws_iam_policy_document.execution_secrets.json
}

# The app's own permissions: UpdateItem, the one call the code makes (internal/simstate), on the one
# table that records whether a simulation runs (state.tf), and only for the one item whose key is
# "simulation" (simstate.ItemID): dynamodb:LeadingKeys is the partition key of the item touched, so
# the credential cannot reach anything else in the table. No other action and no other resource.
resource "aws_iam_role" "task" {
  name               = "${local.name}-task"
  assume_role_policy = data.aws_iam_policy_document.ecs_tasks_assume.json
}

resource "aws_iam_role_policy" "task_state" {
  name = "simulation-state"
  role = aws_iam_role.task.id
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect    = "Allow"
      Action    = ["dynamodb:UpdateItem"]
      Resource  = aws_dynamodb_table.state.arn
      Condition = { "ForAllValues:StringEquals" = { "dynamodb:LeadingKeys" = ["simulation"] } }
    }]
  })
}

resource "aws_ecs_cluster" "demo" {
  name = local.name
}

resource "aws_ecs_task_definition" "demo" {
  family                   = local.name
  requires_compatibilities = ["FARGATE"]
  network_mode             = "awsvpc"
  cpu                      = var.task_cpu
  memory                   = var.task_memory
  execution_role_arn       = aws_iam_role.execution.arn
  task_role_arn            = aws_iam_role.task.arn

  runtime_platform {
    operating_system_family = "LINUX"
    cpu_architecture        = "X86_64"
  }

  container_definitions = jsonencode([
    merge({
      name         = "app"
      image        = "${var.image_registry}/automated-api-diagnosis:${local.image_tag}"
      essential    = true
      portMappings = [{ containerPort = 8080, protocol = "tcp" }]
      environment  = local.app_env
      secrets      = local.app_secrets
      logConfiguration = {
        logDriver = "awslogs"
        options = {
          awslogs-group         = aws_cloudwatch_log_group.demo.name
          awslogs-region        = var.aws_region
          awslogs-stream-prefix = "app"
        }
      }
    }, local.registry_auth),
  ])
}

resource "aws_ecs_service" "demo" {
  name            = local.name
  cluster         = aws_ecs_cluster.demo.id
  task_definition = aws_ecs_task_definition.demo.arn
  desired_count   = 1
  launch_type     = "FARGATE"

  # Never two tasks: two simulators would send twice the traffic to one topic.
  deployment_minimum_healthy_percent = 0
  deployment_maximum_percent         = 100
  health_check_grace_period_seconds  = 60

  # A task that cannot start, for example because the image is private, fails the
  # apply instead of retrying until the wait times out.
  deployment_circuit_breaker {
    enable   = true
    rollback = false
  }

  network_configuration {
    subnets          = aws_subnet.public[*].id
    security_groups  = [aws_security_group.task.id]
    assign_public_ip = true
  }

  load_balancer {
    target_group_arn = aws_lb_target_group.app.arn
    container_name   = "app"
    container_port   = 8080
  }

  wait_for_steady_state = true

  depends_on = [
    aws_lb_listener.http,
    aws_secretsmanager_secret_version.demo,
    aws_iam_role_policy.execution_secrets,
    aws_iam_role_policy.task_state,
    # The monitor reads these two topics from the moment it starts, and Flink creates them.
    confluent_flink_statement.create_unhealthy_events,
    confluent_flink_statement.create_anomaly_reports,
  ]
}
