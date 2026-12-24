#!/bin/sh
# F9A8 players/layout matrix, layout order shuffled. Run in muxbench.py's directory in a disposable pod.
L="tcp-2 quic-2 mux-player mux-shared mux-split"
run() { timeout 150 python3 muxbench.py "$@" || echo "{\"failed\": \"$*\"}"; }
for rep in 1 2 3; do
  for net in clean 5mbit loss1; do for n in 1 2 4 8 16 32; do
    for l in $(shuf -e $L); do run $l $net equal $n 15; done
    # same loss with BBR: tells apart the shared congestion window from the mux itself
    if [ $net = loss1 ]; then for l in $(shuf -e quic-2+--cc+bbr mux-player+--cc+bbr mux-shared+--cc+bbr mux-split+--cc+bbr); do run $l $net equal $n 15; done; fi
  done; done
done
echo MATRIX-END
