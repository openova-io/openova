#!/bin/bash
# ACC-221 lab: start [old-password-minutes] | stop | logs <container>
# Four containers share one network namespace that has no network but loopback
# (--network none on the domain controller, the others join it): Samba AD DC, OpenBao
# dev server, FreeRDP shadow server (NLA only) and guacd 1.6.0. Nothing is published
# on the host; nothing leaves the namespace.
D=$(cd "$(dirname "$0")" && pwd)
source "$D/lab.env"
CTL="$R/ctl"
NET=(--network container:acc221-dc)
case "$1" in
start)
  mkdir -p "$CTL" && chmod 700 "$CTL"
  umask 077
  # OpenBao root token and directory administrator password: random, lab only, kept in the
  # run folder that stop removes, never printed.
  head -c 24 /dev/urandom | base64 | tr -d '/+=' > "$CTL/root-token"
  printf 'Lab-%s-9a' "$(head -c 18 /dev/urandom | base64 | tr -d '/+=')" > "$CTL/dc-admin"
  cp "$D/dc-entry.sh" "$D/rdp-entry.sh" "$CTL/"
  # LDAPS certificate of the domain controller with a positive serial number. Samba's own
  # first-start certificate has a random serial that is negative about half the time, and the
  # LDAP plugin (Go) refuses to parse such a certificate ("tls: failed to parse certificate").
  openssl req -x509 -newkey rsa:2048 -nodes -days 2 -set_serial 221 -subj "/CN=dc1.lab.test" \
    -keyout "$CTL/tls-key.pem" -out "$CTL/tls-cert.pem" 2>/dev/null
  # Optional: the domain controller's old password allowed period in minutes (default 60).
  [ -n "$2" ] && echo "$2" > "$CTL/old-pw-period"
  "${P[@]}" run -d --name acc221-dc --network none --hostname dc1 \
    --tmpfs /var/lib/samba:rw,exec --tmpfs /run/samba -v "$CTL:/ctl:ro" \
    localhost/acc221-dc sh /ctl/dc-entry.sh >/dev/null
  # /plugins holds the LDAP secrets plugin that fetch-plugin.sh checked (OpenBao 2.7.2 has no
  # built-in LDAP secrets engine); the driver registers it in the catalog by digest.
  "${P[@]}" run -d --name acc221-bao "${NET[@]}" --user 0 -v "$CTL:/ctl:ro" -v "$R/plugins:/plugins:ro" \
    --entrypoint sh "$BAO" -c 'exec bao server -dev -dev-listen-address=127.0.0.1:8200 -dev-no-store-token -dev-plugin-dir=/plugins -dev-root-token-id="$(cat /ctl/root-token)"' >/dev/null
  "${P[@]}" run -d --name acc221-rdp "${NET[@]}" -e WLOG_LEVEL=DEBUG -v "$CTL:/ctl:ro" \
    localhost/acc221-rdp sh /ctl/rdp-entry.sh >/dev/null
  "${P[@]}" run -d --name acc221-guacd "${NET[@]}" -e WLOG_LEVEL=DEBUG \
    --entrypoint /opt/guacamole/sbin/guacd "$GUACD" -b 127.0.0.1 -l 4822 -f -L debug >/dev/null
  "${P[@]}" ps -a --format '{{.Names}} {{.Status}}' | grep acc221
  ;;
stop)
  # The domain controller owns the shared namespace: remove it after the three that join it.
  "${P[@]}" rm -f -v acc221-guacd acc221-rdp acc221-bao >/dev/null 2>&1
  "${P[@]}" rm -f -v acc221-dc >/dev/null 2>&1
  rm -rf "$CTL"
  "${P[@]}" ps -a --format '{{.Names}}' | grep -c acc221
  ;;
logs)
  "${P[@]}" logs "$2" 2>&1
  ;;
*)
  echo "usage: env.sh start|stop|logs <container>"; exit 2 ;;
esac
