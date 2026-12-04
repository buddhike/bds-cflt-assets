# The catalogue's state: the size the operator chose, whether it is fixed, and how far the load of
# the catalogue got, in one item (id "catalogue", internal/catalogstore). The control task reads it
# when it starts and writes it when the operator changes something, so a control task that is
# replaced carries on with the same catalogue instead of forgetting that one was loaded.
#
# A second item (id "simulation") says which loads run (the live events, and each query scenario):
# a Start is a conditional write on it, so a second Start is ignored. It has optional attributes
# only, and a task that starts resets it to stopped.
#
# Terraform owns the table like everything else, so terraform destroy removes it with the demo: it
# has no deletion protection and no backup, because it holds nothing that outlives the demo. (The
# table the Lightning Table reads is the topic; this one is the app's own notes about it.)
resource "aws_dynamodb_table" "catalogue" {
  name         = "${local.name}-catalogue"
  billing_mode = "PAY_PER_REQUEST"
  hash_key     = "id"

  attribute {
    name = "id"
    type = "S"
  }

  deletion_protection_enabled = false
}
