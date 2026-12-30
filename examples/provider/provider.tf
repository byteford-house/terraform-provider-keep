provider "keep" {
  endpoint = "https://keep.example.com" # or KEEP_ENDPOINT
  api_key  = var.keep_api_key           # or KEEP_API_KEY (sensitive); the key needs the admin role
}
