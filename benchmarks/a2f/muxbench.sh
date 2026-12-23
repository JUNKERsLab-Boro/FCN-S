#!/bin/sh
# The F9A7 layout matrix; run from the directory of muxbench.py in a disposable pod.
L="tcp-2 quic-2 mux-player mux-shared"
run() { timeout 120 python3 muxbench.py "$@" || echo "{\"failed\": \"$*\"}"; }
for rep in 1 2 3; do
  for net in clean 5mbit loss1 burst outage; do for l in $L; do run $l $net equal 4 15; done; done
  for l in $L; do run $l 5mbit equal 16 15; run $l 5mbit heavy 4 15; done
done
for l in $L; do run $l 5mbit stall 4 15; run $l 5mbit cut 4 15; done
for l in quic-2 mux-player mux-shared; do run $l 5mbit kill 4 15; done
# resources: 128, 256 (512 streams: the limit) and 300 players; then 64 readers that never read
for n in 128 256 300; do for l in mux-player mux-shared; do RATE=8192 run $l clean equal $n 20; done; done
for l in mux-player mux-shared; do STALL=64 run $l clean stall 128 20; done
echo MATRIX-END
