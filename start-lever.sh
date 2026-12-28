#!/bin/sh
# Lever launcher with crash self-heal: restarts the daemon if it
# exits unexpectedly. Ctrl+C stops for good.
cd "$(dirname "$0")" || exit 1
while true; do
  ./lever-linux "$@"
  echo "Lever exited (code $?), restarting in 3s... Ctrl+C to stop."
  sleep 3
done
