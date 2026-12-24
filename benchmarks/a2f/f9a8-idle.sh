#!/bin/sh
# Idle timeout: how fast a dead client is reclaimed, and which outages a session survives.
run() { timeout 200 python3 muxbench.py "$@" || echo "{\"failed\": \"$*\"}"; }
for rep in 1 2 3; do for idle in 30 45 90; do for load in kill term; do run mux-shared+--idle+$idle 5mbit $load 4 15; done; done; done
for rep in 1 2; do for o in 5 12 20 35 60; do for idle in 30 45 90; do
  for f in "" "+--cc+bbr+--kick"; do OUTAGE=$o run "mux-shared+--idle+$idle$f" outage equal 4 110 | sed "s/^{/{\"outage_s\": $o, /"; done
done; done; done
echo MATRIX-END
