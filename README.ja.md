# FCN-S — FCN Storage

FCN-S は、自宅の Paper サーバーがすでに送ったチャンクパケットを VPS 上の永続・容量制限つきキャッシュに保存し、
次回以降は自宅の上り回線に短い参照だけを流すことで、Minecraft の通信量を減らします。
圧縮とメモリ上のミラーキャッシュで通信量を減らす [FCN](https://github.com/JUNKERsLab-Boro/FCN) とは別のプロジェクトです。

```
プレイヤー ──(Minecraft 認証・暗号化)──> Gate または Velocity (VPS)
プロキシ ──(平文の Minecraft プロトコル、modern forwarding)──> FCN-S gateway (VPS) ── 永続キャッシュ
FCN-S gateway ══(FCN-S プロトコル、WireGuard 内)══> FCN-S origin (自宅) ──> Paper
```

## 概要

- Go 製。クライアント側の Mod は不要で、通常の Java 版クライアントと従来のサーバーアドレスで接続できます。
- VPS 上の **gateway** が永続・容量制限つきのコンテンツアドレス型キャッシュを持ち、自宅の Paper の隣の **origin** が、
  gateway がすでに持つチャンクパケットを短い参照に置き換えます。
- 両者は認証付きの FCN-S プロトコル（事前共有鍵、HMAC）で通信します。WireGuard 内での利用を想定した構成例は
  [docs/DEPLOY.md](docs/DEPLOY.md) にあります。
- 前段に、Minecraft の認証と暗号化を終端するプロキシ（[Gate](https://github.com/minekube/gate) や Velocity、
  modern forwarding）を置きます。プレイヤーのオンライン認証は無効化しません。

## 実測結果（試験環境）

試験用 Paper 1.21.11（圧縮閾値 256）、Gate（modern forwarding）、試験用 gateway と origin に対し、mineflayer の Bot が
繰り返し参加して測定しました。数値は、参照を使わない同じ Minecraft ストリームと比べて、gateway-origin 間で
送られなかったバイト数の割合です。小さな試験ワールドと少数の Bot での値であり、保証値ではありません。

| 状況 | 結果 |
|---|---|
| 初回参加（キャッシュ空） | 通信量はアプリケーションのバイト数より 0.4〜1.7% **増加**（フレームヘッダ、参照なし） |
| キャッシュが温まった後の再訪（チャンク不変） | 実行ごとに 41〜82% 削減（例: 63.5%、80.1%、3 人×2 回の 6 セッションで 82%） |
| Paper 再起動後の最初の再訪 | 参照 0 件（チャンクの内容が変わるため）。次の再訪で参照が復活（80.1%） |

新しく生成されたワールドでは、照明が落ち着くまでチャンクの内容が参加ごとに変わるため、初期の再訪は一致しません。

## インストール

[Releases](https://github.com/JUNKERsLab-Boro/FCN-S/releases) に linux/amd64 と linux/arm64 の静的バイナリがあり、ライブラリの追加は不要です。
`fcns-gateway-linux-ARCH`（VPS）、`fcns-origin-linux-ARCH`（自宅）、`SHA256SUMS` をダウンロードし、次を実行します。

```sh
sha256sum -c --ignore-missing SHA256SUMS && chmod +x fcns-*-linux-*
```

設置は [docs/DEPLOY.md](docs/DEPLOY.md)、リリースの作り方は [docs/RELEASING.md](docs/RELEASING.md)（英語）にあります。v1.1.0-rc1 までのバイナリは
libdeflate なしのため、変わったチャンクの削減量が小さくなります。gateway と origin には同じ種類のビルドを使ってください。

## 制限と既知の問題

- キャッシュするのはプレイ状態の Chunk Data のみです（クライアントのプロトコル 764〜775）。他の通信はそのまま通します。
- 暗号化された通信はキャッシュできません。origin は平文の Minecraft フレームを見る必要があるため、前段のプロキシで
  プレイヤーの暗号化を終端し、gateway-origin 間は WireGuard と認証付き FCN-S プロトコルで保護してください。
- origin の待ち受けは、信頼できないネットワークに公開しないでください。
- 統合版（Geyser/Floodgate）の経路は FCN-S の対象外です。
- gateway と origin の間は TCP が既定です。QUIC（BBR、共有接続 1 本、control stream）は `transport: quic` と書いたときだけ使います。
  本番には未導入です。設定、監視、段階的移行、切り戻しは [docs/QUIC.md](docs/QUIC.md)（英語）、リリースノート案は
  [docs/RELEASE-v3-quic.md](docs/RELEASE-v3-quic.md)（日本語あり）にあります。
- v3 と QUIC は試験環境でのみ検証しています（合成プレイヤーと独立したクライアント実装）。QUIC 経由の公式 Java クライアント、
  統合版の実ログイン、数日間の運転、第三者によるセキュリティ監査は未実施です。

## ライセンスと表記

MIT ライセンス。Copyright (c) 2026 JUNKERsLab-Boro。コピーや派生物には、著作権表示とライセンス文を残してください。
元プロジェクト: FCN-S、https://github.com/JUNKERsLab-Boro/FCN-S

- 設計: [DESIGN.md](DESIGN.md)（日本語）。英語の README: [README.md](README.md)。
