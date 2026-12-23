# Source transparency -- forward the original client identity to the
# pool's backends with XCLIENT. See docs/operations.md § Source
# transparency (XCLIENT).
#
# With xclient = true every backend leg announces the real client (IP,
# source port, HELO name, protocol, authenticated login) before MAIL,
# instead of appearing as bifrost itself. Every backend in the pool must
# advertise XCLIENT -- most servers only do so for trusted proxy IPs
# (e.g. Postfix's smtpd_authorized_xclient_hosts) -- or it is marked
# incompatible.

listener {
  bind     = "0.0.0.0:25"
  hostname = "mail.example.com"
}

pool "fronted" {
  balance = "roundrobin"

  xclient = true

  # Opt-in per-client-IP counter (bifrost_backend_xclient_addr_total).
  # Every distinct client address becomes a permanent Prometheus
  # series: enable only when the client set is small and bounded.
  # xclient_addr_metric = true

  server "mta1" {
    address = "192.0.2.11:25"
  }
}

routing {
  default_pool = "fronted"
}
