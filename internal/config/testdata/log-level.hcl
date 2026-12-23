# log_level is case-insensitive in the file; Load lowercases it so the
# rest of the program compares one spelling.
log_level = "DEBUG"

listener {
  bind     = "127.0.0.1:0"
  hostname = "bifrost.test"
}

pool "internal" {
  balance = "roundrobin"
  server "s1" { address = "192.0.2.1:25" }
}

routing { default_pool = "internal" }
