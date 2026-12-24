#!/bin/sh
# F9A6's conditions, variants and repetitions on the corrected harness, then a control with the old setup.
# Run in this directory in a disposable pod: BIN=... sh f9a8-matrix.sh
ALL=tcp-none,quic-none,quic-none-adapt,quic-none-bbr,quic-none-bbr-ctl,quic-none-bbr-ctl-dyn-kick,quic-none-bbr-dyn,quic-none-bbr-kick,quic-none-kick,quic-none-reno,quic-none-rst,quicdg-none-bbr,quic-none-adapt-kick
REPS=5 VARIANTS=$ALL python3 netbench.py bloat-1mbit,rtt200-loss13,rtt30,rtt30-1mbit,rtt30-burst,rtt30-loss13,rtt30-loss20,rtt30-outage10s,rtt30-outage3s,rtt400,step-bw,step-rtt > f9a8-main.jsonl
GSO=1 REPS=3 VARIANTS=tcp-none,quic-none,quic-none-bbr python3 netbench.py rtt30-1mbit,rtt30-loss13,rtt30-outage10s,multi4-5mbit > f9a8-oldsetup.jsonl
REPS=3 VARIANTS=$ALL python3 netbench.py rtt30-256k > f9a8-slow.jsonl
REPS=3 VARIANTS=$ALL python3 netbench.py multi4-5mbit,multi8-10mbit-loss1 > f9a8-multi.jsonl
REPS=3 VARIANTS=tcp-none,quic-none,quic-none-bbr,quic-none-bbr-ctl-dyn-kick,quic-none-bbr-kick,quic-none-kick python3 netbench.py rtt30-outage12s,rtt30-outage15s,rtt30-outage5s,rtt30-outage8s > f9a8-sweep.jsonl
echo MATRIX-END
