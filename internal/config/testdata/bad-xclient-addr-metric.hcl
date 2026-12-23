# xclient_addr_metric without xclient = true counts nothing, ever;
# validation rejects the inert knob instead of shipping a dead metric.
listener {
  bind     = "127.0.0.1:0"
  hostname = "bifrost.test"
}

pool "fronted" {
  balance             = "roundrobin"
  xclient_addr_metric = true

  server "s1" { address = "192.0.2.1:25" }
}

routing { default_pool = "fronted" }
