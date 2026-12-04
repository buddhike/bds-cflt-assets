# Whether a simulation is running, in one item (internal/simstate). A start is a conditional
# write on it, so two people pressing Start agree on who started, and the state survives a
# replaced task. A task that starts finds nothing running and records that.
#
# Terraform owns the table like everything else, so terraform destroy removes it with the demo:
# no deletion protection and no backup, because it holds nothing that outlives the demo. Its name
# carries the instance's suffix, so two instances never share one.
resource "aws_dynamodb_table" "state" {
  name         = "${local.name}-state"
  billing_mode = "PAY_PER_REQUEST"
  hash_key     = "id"

  attribute {
    name = "id"
    type = "S"
  }

  deletion_protection_enabled = false
}
