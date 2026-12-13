# First-boot trust of the machine's management access. When the cluster
# publishes the public keys of the SSH CA of OpenBao (ConfigMap
# machine-access, variable ssh_ca_public_keys), the first boot adds the user
# catalyst-ops, which the machine runner signs in as. Only a certificate of
# that CA naming the principal mr-<machine_namespace>, the runner's service
# account in the machine's namespace, signs it in; it has no password and no
# authorized key. The sshd drop-in comes first in sshd_config.d, so its
# TrustedUserCAKeys wins. That setting is global: for every local account,
# not only catalyst-ops, sshd accepts a certificate of this CA that names the
# account itself as a principal. The principals file applies to catalyst-ops
# only; the other accounts of the image stay closed to the CA only while it
# signs no certificate naming them. cloud-init writes the files before sshd
# starts.
#
# The machine's own first-boot data stays as given: with no CA key it is
# user_data unchanged; with no user_data it is this cloud-config alone; with
# both it is a MIME multipart document, the user's part first and this part
# second, merged by appending its lists (users, write_files) to the user's.
locals {
  access_boundary = "catalyst-first-boot"

  access_config = length(var.ssh_ca_public_keys) == 0 ? "" : "#cloud-config\n${yamlencode({
    users = ["default", {
      name        = "catalyst-ops"
      lock_passwd = true
      shell       = "/bin/bash"
      sudo        = "ALL=(ALL) NOPASSWD:ALL"
    }]
    write_files = [
      { path = "/etc/ssh/catalyst_user_ca.pub", permissions = "0644", content = "${join("\n", var.ssh_ca_public_keys)}\n" },
      { path = "/etc/ssh/auth_principals/catalyst-ops", permissions = "0644", content = "mr-${var.machine_namespace}\n" },
      { path = "/etc/ssh/sshd_config.d/00-catalyst-ops.conf", permissions = "0644", content = "TrustedUserCAKeys /etc/ssh/catalyst_user_ca.pub\nMatch User catalyst-ops\n  AuthorizedPrincipalsFile /etc/ssh/auth_principals/%u\n  AuthenticationMethods publickey\n" },
    ]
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
