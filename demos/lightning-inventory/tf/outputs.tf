# Launchpad's interface: where the user goes to use the demo. Without a public key (launchpad
# gave none: the legacy mode) the link carries the access token, so the output is sensitive:
# Terraform will not print it, and `terraform output -raw launchpad_url` still reads it. With a key
# the link is signed by Launchpad and carries no token (docs/specs/launchpad.md, "Access").
output "launchpad_url" {
  description = "Open this to use the demo. In the legacy mode it includes the access token; with signed links (launchpad_access_public_key set) it is just the address."
  value       = var.launchpad_access_public_key == "" ? "https://${aws_cloudfront_distribution.demo.domain_name}/?access=${random_password.access_token.result}" : "https://${aws_cloudfront_distribution.demo.domain_name}/"
  sensitive   = true
}

# Launchpad's control hook: where it posts a command to the running demo, and the bearer token. It
# is sensitive (the token). The URL is HTTPS on CloudFront, which reaches the control task: the
# route /control is outside the cookie gate and takes only this token.
output "launchpad_control" {
  description = "Launchpad's control hook: a JSON {url, token}. The token is the demo's own control token."
  value = jsonencode({
    url   = "https://${aws_cloudfront_distribution.demo.domain_name}/control"
    token = random_password.control_token.result
  })
  sensitive = true
}

output "cloudfront_domain_name" {
  value = aws_cloudfront_distribution.demo.domain_name
}

output "environment_id" {
  value = confluent_environment.demo.id
}

output "kafka_cluster_id" {
  value = confluent_kafka_cluster.demo.id
}

output "topic" {
  value = local.topic
}

output "metrics_namespace" {
  description = "CloudWatch namespace of the latency metrics."
  value       = local.metrics_namespace
}

output "log_group" {
  description = "CloudWatch log group with the tasks' output."
  value       = aws_cloudwatch_log_group.demo.name
}
