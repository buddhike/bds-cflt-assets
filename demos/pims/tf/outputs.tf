# Launchpad's interface: where the user goes to use the demo.
#
# With a public key set (Launchpad passes one to a demo that declares the variable), Launchpad
# signs the link itself and this is the bare address: no token is in it. With none, it is what it
# always was, and the link carries the access token. Either way the output is sensitive, since
# the second form has a secret in it: Terraform will not print it, and
# `terraform output -raw launchpad_url` still reads it.
output "launchpad_url" {
  description = "Open this to use PIMS. With a launchpad_access_public_key it is the bare address, which Launchpad turns into a signed link. Without one it includes the access token."
  value       = var.launchpad_access_public_key == "" ? "https://${aws_cloudfront_distribution.pims.domain_name}/?access=${random_password.access_token.result}" : "https://${aws_cloudfront_distribution.pims.domain_name}/"
  sensitive   = true
}

# Launchpad calls this before it destroys the demo, so the app can switch Tableflow off.
# See docs/specs/launchpad.md. JSON, so the address and the token are read together. The token is
# the shutdown token, not the access token.
#
# depends_on keeps it from changing before the new task is up. Launchpad reads this output from
# the state to tear the demo down, and the task accepts the token it was started with: if an
# update failed before the task was replaced, the old output and the old task still agree.
output "launchpad_shutdown" {
  description = "Where and how Launchpad asks PIMS to shut down: a POST to url with the token as a bearer token."
  value = jsonencode({
    url   = "https://${aws_cloudfront_distribution.pims.domain_name}/shutdown"
    token = random_password.shutdown_token.result
  })
  sensitive  = true
  depends_on = [aws_ecs_service.pims]
}

# Launchpad calls this to give the running demo a command, today only to stop its simulation.
# See docs/specs/launchpad.md. The token is the control token, which is nothing else's.
output "launchpad_control" {
  description = "Where and how Launchpad sends PIMS a command: a POST to url with the token as a bearer token."
  value = jsonencode({
    url   = "https://${aws_cloudfront_distribution.pims.domain_name}/control"
    token = random_password.control_token.result
  })
  sensitive  = true
  depends_on = [aws_ecs_service.pims]
}

output "cloudfront_domain_name" {
  value = aws_cloudfront_distribution.pims.domain_name
}

output "load_balancer_dns_name" {
  description = "The internal load balancer behind CloudFront. It is not reachable from the internet."
  value       = aws_lb.pims.dns_name
}

output "environment_id" {
  value = confluent_environment.pims.id
}

output "kafka_cluster_id" {
  value = confluent_kafka_cluster.pims.id
}

output "log_group" {
  description = "CloudWatch log group with the output of all four containers."
  value       = aws_cloudwatch_log_group.pims.name
}
