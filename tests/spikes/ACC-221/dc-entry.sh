#!/bin/sh
# Lab-only Samba AD domain controller for ACC-221: realm LAB.TEST, domain LAB.
# /var/lib/samba is a tmpfs, so the directory is gone when the container stops.
# The administrator password is read from the run folder and never printed.
set -e
rm -f /etc/samba/smb.conf
mkdir -p /run/samba /var/lib/samba/private /var/lib/samba/sysvol /var/lib/samba/bind-dns
# Rootless podman cannot write security.* extended attributes, so the NT ACLs of sysvol
# are kept in a tdb (xattr_tdb) instead of the file system.
# "old password allowed period" (minutes, Samba default 60) is how long the domain controller
# still accepts the previous password after a change; env.sh start <minutes> sets it.
WINDOW=60
[ -s /ctl/old-pw-period ] && WINDOW=$(cat /ctl/old-pw-period)
samba-tool domain provision --realm=LAB.TEST --domain=LAB --server-role=dc \
  --dns-backend=NONE --host-name=dc1 --adminpass="$(cat /ctl/dc-admin)" \
  --option="vfs objects = dfs_samba4 acl_xattr xattr_tdb" >/tmp/provision.log 2>&1 \
  || { tail -30 /tmp/provision.log; exit 1; }
# The LDAPS certificate env.sh made (positive serial); Samba generates none when key.pem exists.
mkdir -p /var/lib/samba/private/tls
cp /ctl/tls-key.pem /var/lib/samba/private/tls/key.pem
cp /ctl/tls-cert.pem /var/lib/samba/private/tls/cert.pem
cp /ctl/tls-cert.pem /var/lib/samba/private/tls/ca.pem
chmod 600 /var/lib/samba/private/tls/key.pem
# provision does not write this option into smb.conf, so it is added to [global] here.
sed -i "/^\[global\]/a\\	old password allowed period = $WINDOW" /etc/samba/smb.conf
echo "provision: ok ($(grep -c . /tmp/provision.log) log lines), smb.conf:$(grep 'old password allowed period' /etc/samba/smb.conf)"
# Three accounts that OpenBao's library sets hand out (acc.lab.rdp1, acc.other.rdp1 and the
# probe set of the matrix test); their first passwords are random and known to nobody.
samba-tool user add acc-rdp-1 --random-password >/dev/null
samba-tool user add acc-rdp-2 --random-password >/dev/null
samba-tool user add acc-rdp-3 --random-password >/dev/null
echo "users: acc-rdp-1 acc-rdp-2 acc-rdp-3 created with random passwords"
exec samba -i -M single --debuglevel=1
