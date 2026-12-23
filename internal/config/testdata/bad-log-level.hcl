# An unknown log_level is a config error, not a silent fallback to info.
log_level = "verbose"

listener {
  bind     = "127.0.0.1:0"
  hostname = "bifrost.test"
}

pool "internal" {
  balance = "roundrobin"
  server "s1" { address = "192.0.2.1:25" }
}

routing { default_pool = "internal" }
