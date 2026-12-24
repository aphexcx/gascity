#!/usr/bin/env bash
# start.sh COMMAND...: root's part. Three processes of root's stay beside the city, where an ordinary
# user cannot read their open files; the command runs as that ordinary user.
for _ in 1 2 3; do sleep 3000 & done
exec setpriv --reuid=1001 --regid=1001 --clear-groups env HOME=/home/agent "$@"
