# xclient forwards the original client identity to the pool's backends.
# One pool with the knob (static server + dns template, so both member
# shapes inherit the probe-side copy), one without (default off).
listener {
  bind     = "127.0.0.1:0"
  hostname = "bifrost.test"
}

pool "fronted" {
  balance             = "roundrobin"
  xclient             = true
  xclient_addr_metric = true

  server "s1" { address = "192.0.2.1:25" }
  server_dns "mta" {
    address = "mta.pool.example:25"
  }
}

pool "plain" {
  balance = "roundrobin"
  server "s1" { address = "192.0.2.2:25" }
}

routing { default_pool = "plain" }
