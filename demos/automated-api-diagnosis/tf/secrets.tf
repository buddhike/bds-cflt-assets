# Everything secret reaches the container through one Secrets Manager secret, not
# through the task definition, which anyone who can describe the task reads.

# The key of the session cookie. In the legacy mode it is also in the link Launchpad shows; with
# signed links it is in no URL at all.
#
# A public key is a keeper, so the token is made again when an instance moves from legacy to
# signed links (and back). Otherwise the token in the old legacy link, which people may still
# have, could keep signing session cookies (internal/server/accesslink.go) for an expiry of its
# own choosing, and a legacy link would not end when the update succeeds, as the spec says it
# does. Legacy instances have no keepers, so an ordinary update keeps the token they have: adding
# keepers to a password that already exists would replace it, which Terraform shows as "forces
# replacement" (null to a map), and every legacy token would rotate on its first update for no
# reason.
resource "random_password" "access_token" {
  length  = 32
  special = false

  keepers = var.launchpad_access_public_key != "" ? { signed = "true" } : null
}

# The bearer token of POST /control, Launchpad's hook for stopping the simulation. It is not the
# access token: that one opens the UI, and neither can stand in for the other.
resource "random_password" "control_token" {
  length  = 32
  special = false
}

resource "aws_secretsmanager_secret" "demo" {
  name        = "${local.name}/config"
  description = "Credentials of the ${local.name} automated API diagnosis demo"
  # Deleted at once on destroy. Waiting out the recovery window would leave a
  # secret nobody asked to keep.
  recovery_window_in_days = 0
}

resource "aws_secretsmanager_secret_version" "demo" {
  secret_id = aws_secretsmanager_secret.demo.id
  secret_string = jsonencode({
    ACCESS_TOKEN           = random_password.access_token.result
    CONTROL_TOKEN          = random_password.control_token.result
    KAFKA_API_KEY          = confluent_api_key.kafka.id
    KAFKA_API_SECRET       = confluent_api_key.kafka.secret
    SCHEMA_REGISTRY_KEY    = confluent_api_key.schema_registry.id
    SCHEMA_REGISTRY_SECRET = confluent_api_key.schema_registry.secret
  })
}
