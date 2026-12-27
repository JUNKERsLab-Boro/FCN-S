# FCN-S の本番導入と切り戻し（手順書・未実施）

構成: Velocity（VPS）→ fcns-gateway（VPS）→ WireGuard → fcns-origin（自宅）→ Paper 1.21.11。
FCN-S のトンネルプロトコル（現行 v3、v1.0.0-rc1 の相手とは v2 で通信）は FCN v2/v3/v4 とも、FCN-S v1（S8F4）とも互換性がない（ハンドシェイクで拒否される）。v1.0.0-rc1 からの更新は origin が先、切り戻しは gateway が先。gateway と origin は必ず両方 FCN-S にする。
FCN v4 と同時に動かせるように、FCN-S は別のポートを使う。そのため、切り替えは Velocity のバックエンドのアドレスを変えるだけで済む。

**この手順は、まだ一度も実施していない。** 実施前に必ず所有者の承認を得ること。
実施時は、メンテナンスの告知、既存の FCN v4 と Velocity の設定のバックアップ、プレイヤーがいない時間帯の選択を行う。

TCP で動いている FCN-S を QUIC に移す手順は、この文書ではなく [QUIC.md](QUIC.md) の「staged plan」にある（隔離環境で全段階と切り戻しを実証済み、本番では未実施）。

## 0. 事前確認（読み取りのみ）

- VPS の空きメモリ。Velocity と同居させる場合の目安: gateway の RSS は合成試験で 29〜31 MiB（20 セッション、キャッシュ 28 MiB）。実際の Minecraft、VPS 上での値は未測定。
- VPS の空きディスク: `cache.max_bytes` + `cache.min_free_bytes` 以上。
- 自宅側: Paper が 127.0.0.1 だけで待ち受けていること。WireGuard のアドレス。
- `portctl list` で公開状態を確認するだけにする（FCN-S の導入で公開ポートは変わらない。gateway は 127.0.0.1 で待ち受ける）。

## 1. 配置

1. 両側に同じビルドの `fcns-gateway` / `fcns-origin` を置く（`go build -o bin/ ./cmd/...`、VPS 用は `GOOS=linux GOARCH=amd64`）。
2. 鍵: `openssl rand -hex 32 > /etc/fcns/key; chmod 600 /etc/fcns/key`。同じ内容を、安全な経路で両側に置く。Git やチャットには載せない。
3. 設定: `fcns-gateway.example.yaml`、`fcns-origin.example.yaml` を元に作る。origin の `listen` は WireGuard のアドレスだけにする。
4. 起動確認: origin を起動し、次に gateway を起動する。ログに `listening` があり、警告がないことを確認する。

## 2. 切り替え前の試験

本番の Velocity を変える前に、テスト用の Velocity（別ポート）か直接の接続で確認する。

- ログイン、移動、チャット、再ログイン（2 回目の参照ヒット）
- gateway の再起動後の再ログイン
- `kill -USR1 <pid>` の統計: gateway の `RefMisses` が少ないこと、origin の `Wants` が 0 に近いこと

## 3. 切り替え

1. Velocity の `velocity.toml` をバックアップする。
2. `[servers]` のバックエンドを gateway の `listen`（例 `127.0.0.1:25587`）に変える。
3. Velocity を再起動する（接続中のプレイヤーは切断される）。
4. FCN v4 の gateway / origin は止めずに残す（切り戻し用）。

## 4. 監視

- 1 分ごとの stats ログ、警告・エラーの有無
- gateway の RSS、キャッシュディレクトリの大きさ、VPS の空きディスク
- プレイヤーからの不具合報告（チャンクの欠け、切断）

## 5. 切り戻し

次の場合は直ちに切り戻す: チャンクの表示異常、ログイン失敗、gateway / origin の異常終了の繰り返し、メモリ不足。

1. `velocity.toml` をバックアップした内容に戻す（FCN v4 のアドレス）。
2. Velocity を再起動する。
3. fcns-gateway / fcns-origin に SIGTERM を送る（正常終了で known ファイルを保存する）。
4. キャッシュは削除しなくてよい。調査のために残す。消す場合は所有者の承認を得る。

キャッシュに問題が疑われる場合（データは毎回 SHA-256 で検査されるため、壊れたデータは送られない設計）でも、`cache.dir` と `known_file` を別名に移せば、次回は空のキャッシュから始まる。origin は gateway の新しい epoch を見て known を空にする。
