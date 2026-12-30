# First-boot trust of the machine's management access. When the cluster
# publishes the public keys of the SSH CA of OpenBao (ConfigMap
# machine-access, variable ssh_ca_public_keys), the first boot adds the user
# catalyst-ops, which the machine runner signs in as. It has no password and
# no authorized key: only a certificate of that CA naming the principal
# mr-<machine_namespace>, the runner's service account in the machine's
# namespace, signs it in.
#
# The sshd drop-in comes first in sshd_config.d, so its settings win. It sets
# TrustedUserCAKeys and AuthorizedPrincipalsFile together, globally, before
# its Match block. For every local account, sshd accepts a certificate of
# this CA only when one of the certificate's principals is listed in that
# account's own file /etc/ssh/auth_principals/<account>. The first boot
# writes one such file, for catalyst-ops. The image's own accounts (its
# default user, root) have none, so no certificate of the CA signs them in,
# whatever principals it names. This matters because the same CA signs the
# certificates of access sessions, whose principals the author of an
# AccessTarget chooses. This concerns certificates of the CA only: the keys
# and passwords of the image's own accounts are untouched, because sshd reads
# the principals file only for a CA listed in TrustedUserCAKeys.
#
# cloud-init writes the files before sshd starts. write_files creates the
# missing directory /etc/ssh/auth_principals with os.makedirs as root under
# the cloud-init service's umask 022, and chowns it to its default owner
# root:root: mode 0755, owned by root, as sshd's StrictModes requires of the
# principals file's directories.
#
# The logins of access_logins are the accounts an access session signs in as
# (the principals of an AccessTarget of the machine's namespace that names
# this machine by ssh.machineRef). Each is added like catalyst-ops but without
# sudo, and joins its Match. Its principals file holds the one principal
# acc.<machine_namespace>.<login>, never the bare login: the access controller
# names that principal in a session's certificate only for a target of the
# machine's own namespace that names the machine by reference, so a target of
# another namespace that names the machine's address, with the same login as
# its principal, gets a certificate this machine refuses. The form cannot be
# forged from another namespace: a namespace name holds no dot and a login
# holds none either, so acc.<namespace>.<login> has one reading.
#
# The machine's own first-boot data stays as given: with no CA key it is
# user_data unchanged; with no user_data it is this cloud-config alone; with
# both it is a MIME multipart document, the user's part first and this part
# second, merged by appending its lists (users, write_files) to the user's.
locals {
  access_boundary = "catalyst-first-boot"

  access_config = length(var.ssh_ca_public_keys) == 0 ? "" : "#cloud-config\n${yamlencode({
    users = concat(["default", {
      name        = "catalyst-ops"
      lock_passwd = true
      shell       = "/bin/bash"
      sudo        = "ALL=(ALL) NOPASSWD:ALL"
    }], [for l in var.access_logins : { name = l, lock_passwd = true, shell = "/bin/bash" }])
    write_files = concat([
      { path = "/etc/ssh/catalyst_user_ca.pub", permissions = "0644", content = "${join("\n", var.ssh_ca_public_keys)}\n" },
      { path = "/etc/ssh/auth_principals/catalyst-ops", permissions = "0644", content = "mr-${var.machine_namespace}\n" },
      { path = "/etc/ssh/sshd_config.d/00-catalyst-ops.conf", permissions = "0644", content = "TrustedUserCAKeys /etc/ssh/catalyst_user_ca.pub\nAuthorizedPrincipalsFile /etc/ssh/auth_principals/%u\nMatch User ${join(",", concat(["catalyst-ops"], var.access_logins))}\n  AuthenticationMethods publickey\n" },
    ], [for l in var.access_logins : { path = "/etc/ssh/auth_principals/${l}", permissions = "0644", content = "acc.${var.machine_namespace}.${l}\n" }])
  })}"

  user_data = (
    local.access_config == "" ? var.user_data :
    var.user_data == "" ? local.access_config :
    join("\n", [
      "Content-Type: multipart/mixed; boundary=\"${local.access_boundary}\"",
      "MIME-Version: 1.0",
      "",
      "--${local.access_boundary}",
      "Content-Type: text/plain; charset=\"utf-8\"",
      "MIME-Version: 1.0",
      "",
      trimsuffix(var.user_data, "\n"),
      "--${local.access_boundary}",
      "Content-Type: text/cloud-config; charset=\"utf-8\"",
      "MIME-Version: 1.0",
      "Merge-Type: list(append)+dict(no_replace,recurse_list)+str()",
      "",
      trimsuffix(local.access_config, "\n"),
      "--${local.access_boundary}--",
      "",
    ])
  )
}
