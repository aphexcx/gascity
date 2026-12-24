#!/bin/sh
# tests.sh PATTERN: the package's own tests of this road, from an empty environment, in a folder of their own
d=$(mktemp -d -p /work) && cd "$d" && exec env -i HOME=/home/agent USER=agent PATH=/usr/local/bin:/usr/bin:/bin LANG=C.UTF-8 TMPDIR="$d" GC_FAST_UNIT=0 GIT_CONFIG_NOSYSTEM=1 GIT_CONFIG_GLOBAL=/dev/null /opt/gc.test -test.v -test.timeout=500s -test.run "$1"
