#!/bin/sh
# Old (F9A6) and new (F9A8) scores with the same F9A5 formula over the same files.
cd "$(dirname "$0")"
for b in tcp-none quic-none quic-none-bbr; do
  echo "## OLD $b"; python3 score.py $b f9a6-main.jsonl f9a6-slow.jsonl f9a6-multi.jsonl f9a6-sweep.jsonl f9a6-extra.jsonl
  echo "## NEW $b"; python3 score.py $b f9a8-main.jsonl f9a8-slow.jsonl f9a8-multi.jsonl f9a8-sweep.jsonl
done
