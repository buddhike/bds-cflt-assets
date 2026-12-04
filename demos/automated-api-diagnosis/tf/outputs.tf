# Launchpad's interface: where the user goes to use the demo. With no signing key (an older
# Launchpad) the link carries the access token, so the output is sensitive: Terraform will not
# print it, and `terraform output -raw launchpad_url` still reads it. With a key, Launchpad
# adds a signed link that expires, and the address has no token in it.
output "launchpad_url" {
  description = "Open this to use the demo. Without a signing key it includes the access token. With one it is the bare address."
  value       = var.launchpad_access_public_key == "" ? "https://${aws_cloudfront_distribution.demo.domain_name}/?access=${random_password.access_token.result}" : "https://${aws_cloudfront_distribution.demo.domain_name}/"
  sensitive   = true
}

# Launchpad's control hook: where it sends a command to a running demo (today, to stop the
# simulation), and the bearer token for it. The token is its own, never the access token.
output "launchpad_control" {
  description = "Where Launchpad sends commands to the running demo, and the token. Sensitive."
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

output "flink_compute_pool_id" {
  description = "Where the demo's Flink statements run."
  value       = confluent_flink_compute_pool.demo.id
}

output "log_group" {
  description = "CloudWatch log group with the app's output."
  value       = aws_cloudwatch_log_group.demo.name
}
