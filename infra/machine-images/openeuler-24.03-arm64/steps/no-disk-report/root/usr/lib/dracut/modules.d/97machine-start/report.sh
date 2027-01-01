#!/bin/sh
# A person who asked for a shell (rd.shell or rd.break on the start line) gets it at once.
if getargbool 1 rd.shell || getarg rd.break > /dev/null; then
    machine-start report
else
    machine-start report -again 5m
fi
