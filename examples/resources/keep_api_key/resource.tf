# An API key for a consumer, here a read-only one for a Hermes profile. Keep
# returns the secret when the key is created: it is in the state (sensitive),
# from where it can go to a secret store.
resource "keep_api_key" "hermes" {
  name = "hermes"
  role = "noc"
}

# A key for a webhook sender. Change regenerate_version (any other number) to
# get a new secret in place: the id stays, the old secret stops working.
resource "keep_api_key" "grafana" {
  name               = "grafana"
  role               = "webhook"
  regenerate_version = 1
}

# The names have no spaces, and a name that was used once cannot be used again
# (Keep keeps a deleted key's row): to rotate use regenerate_version, and to
# change the role use a new name.

output "hermes_keep_api_key" {
  value     = keep_api_key.hermes.secret
  sensitive = true
}
