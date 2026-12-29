# FCN-S v3 with QUIC: release notes (draft)

**Draft. No tag exists, nothing is in production.** 日本語は[下](#日本語)にあります。
Numbers are medians of few runs with synthetic players; conditions and ranges in [F9A9](experiments/F9A9.md) and [F9A10](experiments/F9A10.md).

## What is new since v1.0.0-rc1

- **QUIC between gateway and origin, on request** (`transport: quic`, and `quic_listen` on the origin): BBR, one connection shared by all players, a
  prioritized control stream for Keep Alives, TLS 1.3 with keys derived from the existing pre-shared key. **The default stays TCP.**
- **Fallback:** when UDP does not get through, sessions use TCP; new sessions return to QUIC once it works again.
- **Tunnel v3** (already in the pre-release v1.1.0-rc1): a changed chunk travels as the difference to its previous version, repeated chunks as short references,
  client protocols 764 to 775. On TCP as well as on QUIC.
- Go 1.27.5 and updated dependencies; `govulncheck` reports none.
- **Binaries** for linux/amd64 and linux/arm64 are static and contain libdeflate: nothing has to be installed. They are about 13 to 16 MB (v1.1.0-rc1: 6 to 7 MB), because of QUIC, the C library
  and debug information. `SHA256SUMS` and `THIRD-PARTY-LICENSES.txt` come with them.

## Architecture

```
proxy - fcns-gateway (VPS, cache) === WireGuard: TCP, one connection per player      === fcns-origin (home) - Paper
                                      or QUIC, one shared connection, a stream each
```

The tunnel protocol is the same on both. Details: [QUIC.md](QUIC.md).

## Performance against TCP

| Situation | TCP | QUIC |
|---|---|---|
| 1% loss, 8 players: Keep Alive p99 (lab, 3 runs) | 1289 ms | 52 ms |
| 20 Mbit/s, 8 players arrive at once, empty cache (real WAN, 2 runs): join / data on the line | 7.8 s / 67 MB | 1.5 s / 13 MB |
| 5 s without link, 8 players: Keep Alive p99 (real WAN, 2 runs) | 16.5 s | 8.4 s |
| origin crash, 32 players: time away (lab, 3 runs) | 9.0 s | 4.5 s |
| clean fast line, 32 players join (lab, 3 runs) | 549 ms | 589 ms |

Everybody arriving at once with an empty cache is TCP's worst case, not everyday play. **On a clean, fast line QUIC brings nothing** and costs CPU.

### CPU goes up

| | TCP | QUIC |
|---|---|---|
| both ends, 32 players (lab, 14 s) | 10.1 s | 13.8 s |
| gateway on the VPS, 4 players | 2% of a core | 4% |
| gateway on the VPS, 32 players arriving together | 7% (delivered far less) | 21% |
| origin, same runs, 30 s | 3.0 s (delivered far less) | 17.5 s |

Raise an origin CPU limit of 500m before switching on QUIC.

## Updating

1. **Origin first**, configuration unchanged. An RC1 origin refuses a v3 gateway.
2. Gateway, configuration unchanged. Everything still runs on TCP.
3. Origin: `quic_listen` on its WireGuard address; let that UDP port through inside WireGuard only.
4. Gateway: `transport: quic`.

RC1 configuration files load unchanged; cache and known set are kept. Every restart disconnects the Java players once.
Waiting times and what to watch: [QUIC.md](QUIC.md#introducing-it-staged-plan-from-tcp-to-quic).

## Rolling back

- To TCP: `transport: tcp` on the gateway (also remove `quic_connections` and `control_stream`, if set) and restart it.
- To RC1: **gateway first**, then origin, each with its old configuration (older builds refuse the new keys).

## Known limits

- UDP blocked in the middle of play: players stand still, are disconnected and rejoin over TCP, 9 to 16 s away in all. Running sessions never move between transports.
- One shared connection: if it breaks, all players rejoin at once.
- Savings hold for test bots; v3 has not carried real players, and v1.0.0-rc1 saves only about 5 to 14% in production. After a Paper restart, terrain that was generated shortly before is sent in
  full again ([PERFORMANCE.md](PERFORMANCE.md)).
- Use release binaries on both sides. A gateway built without libdeflate (this includes the published v1.1.0-rc1 binaries) cannot use the deltas of an origin that has it: changed
  chunks are sent in full and `DeltaFails` rises until the gateway is updated too. No wrong data. From v1.0.0-rc1 this does not happen: it knows no deltas.
- `apernet/quic-go` is a fork without tagged releases; [update policy](QUIC.md#dependencies).
- More in [QUIC.md](QUIC.md#known-issues).

## Not done

- the **original Minecraft Java client** over QUIC (an independent client library, mineflayer, passed);
- a **Bedrock player logging in** beside it (Geyser and Floodgate ran and answered pings);
- **operation for days** (longest runs: 4 h 15 min, 8 players);
- a **security audit by a third party** (own review and tests only).

## 日本語

**案です。タグは未作成、本番には未導入です。** 数値は合成プレイヤーによる少数回の試験の中央値です。

**新しい点（v1.0.0-rc1 から）**

- gateway と origin の間で QUIC を選べます（gateway に `transport: quic`、origin に `quic_listen`）。BBR、全員で共有する 1 本の接続、KeepAlive 用の優先 control stream、既存の事前共有鍵から作る鍵による TLS 1.3。**既定は TCP のままです。**
- UDP が通らないときは TCP を使い、通るようになれば新しいセッションから QUIC に戻ります。
- トンネル v3（v1.1.0-rc1 で公開済み）: 変わったチャンクは前の版との差分、繰り返しは短い参照で送ります。プロトコル 764〜775 に対応。TCP でも有効です。
- 配布バイナリ（linux/amd64、linux/arm64）は libdeflate を含む静的リンクで、追加のインストールは不要です。大きさは約 13〜16 MB（v1.1.0-rc1 は 6〜7 MB）。`SHA256SUMS` と `THIRD-PARTY-LICENSES.txt` が付きます。

**性能（TCP → QUIC）**: 損失 1%・8 人の KeepAlive p99 は 1289 → 52 ms（ラボ 3 回）。実 WAN 20 Mbit/s・空のキャッシュに 8 人同時参加で 7.8 → 1.5 秒、通信量 67 → 13 MB（2 回）。5 秒の瞬断で KeepAlive p99 は 16.5 → 8.4 秒（2 回）。Origin 異常終了からの復帰は 32 人で 9.0 → 4.5 秒（ラボ 3 回）。同時参加は TCP に最も不利な条件です。損失のない速い回線では利点がありません（549 → 589 ms）。

**CPU は増えます**: 両端の合計は 32 人・14 秒間で 10.1 → 13.8 秒（ラボ）。VPS の gateway は 4 人で 1 コアの 2% → 4%、32 人同時参加で 7% → 21%（TCP は配信量がずっと少ない状態）。origin の CPU 上限が 500m なら、QUIC を有効にする前に上げてください。

**更新順序**: ① origin（設定そのまま）→ ② gateway（設定そのまま、TCP）→ ③ origin に `quic_listen`（WireGuard のアドレスのみ）→ ④ gateway に `transport: quic`。RC1 の origin は v3 の gateway を拒否するため、必ず origin が先です。RC1 の設定ファイルはそのまま使えます。再起動のたびに Java 版のプレイヤーは一度切断されます。

**切り戻し**: TCP へは gateway を `transport: tcp` にして再起動するだけです（`quic_connections` と `control_stream` を書いていれば消します）。RC1 へは **gateway が先**、次に origin。設定も元に戻します（古い版は新しいキーを拒否します）。

**既知の制限**: プレイ中に UDP が遮断されると、止まって切断され、TCP で入り直すまで合わせて 9〜16 秒かかります。共有接続が切れると全員が同時に入り直します。削減率は試験用 Bot での値で、v3 に実プレイヤーの実績はなく、本番の v1.0.0-rc1 の削減は約 5〜14% です。Paper の再起動後、生成して間もない地形は全体が送り直されます（[PERFORMANCE.md](PERFORMANCE.md)）。両側とも配布バイナリを使ってください。libdeflate なしの gateway（公開済みの v1.1.0-rc1 のバイナリを含む）は、libdeflate ありの origin の差分を復元できません。変わったチャンクは全体が送り直され、gateway を更新するまで `DeltaFails` が増えます（データは正しいままです）。v1.0.0-rc1 からの更新では起きません。`apernet/quic-go` は正式タグのないフォークです。

**未実施**: 公式 Java クライアントでの確認、統合版プレイヤーの実ログイン、数日間の耐久運用（最長 4 時間 15 分・8 人）、第三者によるセキュリティ監査。
