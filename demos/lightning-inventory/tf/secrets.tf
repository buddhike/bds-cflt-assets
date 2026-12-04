# Everything secret reaches the containers through one Secrets Manager secret, not through
# the task definitions, which anyone who can describe a task reads. Each role is injected
# with only the keys it uses (ecs.tf). Terraform's own keys (the provisioner's) are not here.

# Opens the UI, and nothing else: there is no shutdown hook, so the token cannot tear anything
# down. Only the control task holds it. In the legacy mode (launchpad_access_public_key empty) it
# is in the link Launchpad shows. With signed links it is in no URL: it keys the session cookie.
resource "random_password" "access_token" {
  length  = 32
  special = false

  # A public key is a keeper, so the token is made again when an instance moves between the legacy
  # mode and signed links (either way). In the legacy mode the token is in a link that never expires,
  # and in the signed mode it keys the session cookie: kept, it would let anyone who still held the
  # old link compute a cookie for any expiry. A legacy instance has no keepers (null), so an ordinary
  # update keeps the token it has: adding keepers to a password that exists forces a replacement,
  # even from null to a map.
  keepers = var.launchpad_access_public_key != "" ? { signed = "true" } : null
}

# What the producer and query tasks show the control service. It opens /internal/ and nothing
# else, so a worker that leaks it cannot open the UI.
resource "random_password" "worker_token" {
  length  = 32
  special = false
}

# What Launchpad's control hook sends as its bearer (POST /control). It can stop the simulations
# and do nothing else. Only the control task holds it, and it is the hook's alone: not the access
# token, not the worker token. It is in no URL.
resource "random_password" "control_token" {
  length  = 32
  special = false
}

resource "aws_secretsmanager_secret" "demo" {
  name        = "${local.name}/config"
  description = "Credentials of the ${local.name} Lightning inventory demo"
  # Deleted at once on destroy. Waiting out the recovery window would leave a
  # secret nobody asked to keep.
  recovery_window_in_days = 0
}

resource "aws_secretsmanager_secret_version" "demo" {
  secret_id = aws_secretsmanager_secret.demo.id
  secret_string = jsonencode({
    ACCESS_TOKEN      = random_password.access_token.result
    WORKER_TOKEN      = random_password.worker_token.result
    CONTROL_TOKEN     = random_password.control_token.result
    KAFKA_API_KEY     = confluent_api_key.producer_kafka.id
    KAFKA_API_SECRET  = confluent_api_key.producer_kafka.secret
    GLOBAL_API_KEY    = confluent_api_key.query_global.id
    GLOBAL_API_SECRET = confluent_api_key.query_global.secret
    STATUS_API_KEY    = confluent_api_key.status_global.id
    STATUS_API_SECRET = confluent_api_key.status_global.secret
    CLOUD_API_KEY     = confluent_api_key.control_cloud.id
    CLOUD_API_SECRET  = confluent_api_key.control_cloud.secret
    # The console's own keys (the control task only), apart from the producers' and the
    # query tasks' above.
    CONSOLE_KAFKA_API_KEY     = confluent_api_key.console_kafka.id
    CONSOLE_KAFKA_API_SECRET  = confluent_api_key.console_kafka.secret
    CONSOLE_GLOBAL_API_KEY    = confluent_api_key.console_global.id
    CONSOLE_GLOBAL_API_SECRET = confluent_api_key.console_global.secret
  })
}
