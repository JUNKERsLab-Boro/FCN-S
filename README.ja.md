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

## 通信量の削減率

gateway-origin 間を通らずに済んだバイト数の割合です（セッション全体）。条件、全試行の値、理由は **[docs/PERFORMANCE.md](docs/PERFORMANCE.md)**（英語）にあります。

| バージョン | 場所 | 状況 | 削減率 |
|---|---|---|---|
| **v1.0.0-rc1** | **本番、実プレイヤー** | 最初の一晩 / 最初の 2 日間 | **約 14% / 約 5%** |
| v1（参照のみ） | 試験、Bot | 初回参加 | -0.4〜-1.7%（増加） |
| | | 再参加 | 41〜86%。小さく変化のないワールドでは 97% |
| | | Paper 再起動後の最初の参加 | 約 0% |
| v3（差分あり。main にあり、**本番では未使用**） | 試験、Bot 1 体、配布バイナリ、3〜6 回 | 初回参加 | -1.0〜-1.7%（増加） |
| | | 再参加（変化のないワールド） | 95〜96% |
| | | Paper 再起動後（キャッシュにとって初回 / 2 回目以降） | 77〜83% / 95〜96%（QUIC） |
| | | Paper 再起動後（生成した直後の地形） | **-2〜8%** |
| | | 飛び回る | 23〜88% |

試験の値を実運用に期待しないでください。Bot は同じチャンクに戻りますが、実プレイヤーの長いセッションでは通信の大半がチャンク以外です。本番の削減率が低い理由は、一部しか分かっていません。

## インストール

[Releases](https://github.com/JUNKERsLab-Boro/FCN-S/releases) に linux/amd64 と linux/arm64 の静的バイナリがあり、ライブラリの追加は不要です。
`fcns-linux-ARCH.tar.gz`（v1.1.0-rc1 まではプログラム単体）と `SHA256SUMS` をダウンロードし、次を実行します。

```sh
sha256sum -c --ignore-missing SHA256SUMS && tar -xzf fcns-linux-*.tar.gz
```

中に `fcns-gateway-linux-ARCH`（VPS）、`fcns-origin-linux-ARCH`（自宅）、ライセンス文書が入っています。プログラムを再配布するときは、ライセンス文書も一緒に渡してください。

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

## 独自の部分と既存技術

FCN-S 独自なのはキャッシュの仕組みです（参照、パケット単位の差分、トンネルのプロトコル、保存形式、QUIC 接続の使い方）。**QUIC、BBR、TLS、圧縮は独自技術ではありません。**
QUIC は [Hysteria](https://github.com/apernet/hysteria) 作者による [quic-go](https://github.com/quic-go/quic-go) の派生版、`internal/bbr` は Hysteria 2 からのコピー
（元は [Chromium](https://github.com/google/quiche) の BBR の移植）、圧縮は [libdeflate](https://github.com/ebiggers/libdeflate) です。
ファイルごとの出典、ライセンス、変更点は [THIRD_PARTY.md](THIRD_PARTY.md)（英語）にあります。

## ライセンスと表記

MIT ライセンス。Copyright (c) 2026 JUNKERsLab-Boro。コピーや派生物には、著作権表示とライセンス文を残してください。
元プロジェクト: FCN-S、https://github.com/JUNKERsLab-Boro/FCN-S

- 設計: [DESIGN.md](DESIGN.md)（日本語）。英語の README: [README.md](README.md)。
