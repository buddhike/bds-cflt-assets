# Whether a simulation is running, kept in one item (internal/simstate). A start is a conditional
# write on it, so two people pressing Start at once get one simulation and the second is told.
# The task role (ecs.tf) may read and write this table and nothing else.
#
# Terraform owns the table like everything else, so terraform destroy removes it with the demo: it
# has no deletion protection and no point-in-time recovery, because it holds one flag that a
# restart resets anyway. Its name carries the instance suffix, so two instances never share it.
locals {
  # The key of the one item in the table. It is simstate.ItemID in the Go code, and the task role's
  # policy is limited to it: change them together (contract_test.go checks).
  state_item_key = "simulation"
}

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
