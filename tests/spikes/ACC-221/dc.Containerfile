# ACC-221 spike: a Samba Active Directory domain controller, the lab's test domain (never a production directory).
FROM docker.io/library/alpine:3.20
RUN apk add --no-cache samba-dc openldap-clients
# Rootless podman maps only the ids 0..65536 into the container. Samba hands out the unix ids
# of its built-in groups from 3000000 up, and the provision step that sets the sysvol ACLs then
# fails in setgroups (it panics with "Security context active token stack underflow").
# Move the id range inside the mapped range.
RUN sed -i 's/^lowerBound: 3000000/lowerBound: 30000/; s/^upperBound: 4000000/upperBound: 40000/' \
      /usr/share/samba/setup/idmap_init.ldif && grep -E 'Bound' /usr/share/samba/setup/idmap_init.ldif
