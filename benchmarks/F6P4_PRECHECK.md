# F6P4: pre-deployment checks for v1.0.0-rc1 (no production change made)

- Tag `v1.0.0-rc1` -> commit b8c1fee (matches HEAD). Local tag only, not pushed.
- Build (linux/amd64, CGO_ENABLED=0, -trimpath, go 1.27.4):
  - fcns-gateway  sha256 a2309b7e7f9b51ac3d56e938aa1fd8b09ef38ad1fc332591d9e8e18c28e4dede
  - fcns-origin   sha256 8312d043191efe11d2721e3be6d419ef584f2da1b6758a017a99dd11390de129
- Tests on the tag, run inside the k3s cluster (golang:1.27.4, linux/amd64):
  - go vet ./...: pass
  - go test -race -count=1 ./...: pass (config, relay, store, wire)
- Production topology, read-only: hexbox-mc-prod has the Paper StatefulSet (1.21.11, online-mode true,
  RCON enabled), public NodePorts 30003 (TCP 25565) and 30054/30055 (Bedrock), PVCs hexbox-data 30 GiB and
  hexbox-backups 8 GiB. Test namespace hexbox-mc-test (scaled to 0). No FCN-S resources exist in production.
- Production configuration backed up to a local, mode-600 folder (secret values masked, not in Git).
- VPS: nginx and wg-quick@wg0 active; UDP 19132 open (portctl). Stage-1 would need a new public or
  loopback path, which requires firewall/nginx changes that were not made.
