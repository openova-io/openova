#!/bin/bash
# The report in the start-up image. dracut runs the hooks "emergency" when it gives up on the
# root disk and "shutdown-emergency" when a later part of the start-up fails without a shell.
check() { return 0; }
depends() { echo base; }
install() {
    inst_simple /usr/libexec/machine-start /usr/bin/machine-start
    inst_hook emergency 10 "$moddir/report.sh"
    inst_hook shutdown-emergency 10 "$moddir/report.sh"
}
