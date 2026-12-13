#!/bin/sh
# Lab-only RDP server for ACC-221: the FreeRDP shadow server on a virtual X display,
# accepting Network Level Authentication only (/sec:nla). NTLM is checked against a SAM
# file on this container's memory file system (/dev/shm); the driver writes the one entry
# for the checked-out account there for the duration of the connection test and empties it.
set -e
umask 077
: > /dev/shm/acc221-sam
Xvfb :1 -screen 0 1024x768x24 -nolisten tcp >/tmp/xvfb.log 2>&1 &
sleep 2
export DISPLAY=:1
exec freerdp-shadow-cli /port:3389 /bind-address:127.0.0.1 /sec:nla /sam-file:/dev/shm/acc221-sam
