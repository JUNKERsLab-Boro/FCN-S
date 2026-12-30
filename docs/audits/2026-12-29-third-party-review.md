# 監査記録: 配布ビルドと第三者レビューへの対応（F9A12・F9A13、追補 2026-12-30）

FCN-S の正式な開発記録です。後から分かったことは本文を書き換えず、末尾の「追記」に日付つきで足します。

- 期間: 2026-12-29（監査、main への反映）、2026-12-30（公開済みリリースへの追補）
- 対象: main `beb3973` から `4817ebf`（[PR 2](https://github.com/JUNKERsLab-Boro/FCN-S/pull/2)）、公開済みの `v1.0.0-rc1` と `v1.1.0-rc1`
- きっかけ: Grok によるリポジトリのレビュー
- 実施: Claude Code。承認: リポジトリ所有者。**法律家の確認は受けていません**
- 結論: ライセンス上の不備が見つかったため、**正式リリースは停止中**です。再開の条件は [RELEASING.md](../RELEASING.md) の表です

## 指摘と結果

| 指摘 | 事実 | 対応 |
|---|---|---|
| `internal/bbr` が Hysteria の BBR に似ている | 事実。Hysteria 2 `core/v2.14.1`（`9e099131`）のコピー。9 ファイル中 5 つは同一、残りは import、制約の型、試験の書き方だけの違い。アルゴリズムと設定値は同じ | 版、コミット、変更点を記載 |
| 出典、著作権、ライセンス | **不備あり。** Hysteria の MIT 表示はあったが、その元である Chromium（BSD-3-Clause）と quic-go（MIT）の表示が 2026-12-25 から欠けていた。`internal/bbr` を含むリリースはない | 表示を復元。[THIRD_PARTY.md](../../THIRD_PARTY.md) を作成 |
| 試験と実運用の削減率の区別 | README に本番の値がなかった | 本番 v1.0.0-rc1 は約 14%（最初の一晩）、約 5%（最初の 2 日間）と記載 |
| 旧世代と v3 の区別 | 混在していた | [PERFORMANCE.md](../PERFORMANCE.md) に版と条件ごとに整理 |
| 独自実装と既存技術の区別 | 説明不足 | THIRD_PARTY.md と README に記載。QUIC、BBR、TLS、圧縮は独自技術ではない |

## 監査中に見つけて訂正したこと

- **Paper 再起動後「95.6%」は条件つきだった。** 測り直すと、キャッシュにとって最初の再起動で 77〜83%、2 回目以降で 95〜96%、生成直後の地形では -2〜8%（QUIC）。
- origin の `AppIn` が差分で送ったチャンクを数えておらず、削減率が低めに出ていた。修正済み。
- 内部の記録にあった「本番で 3.9% 増加」は、分母がキャッシュ対象外の通信だけだったための誤り。全通信 4.55 GB に対し送信 4.32 GB で、約 5% の削減。
- 本番で、ある 1.21.11 プレイヤーの参加時にチャンクがほとんど認識されなかった理由は、**分かっていない**。

## 配布ビルド

- linux/amd64、arm64。libdeflate 1.23 と glibc 2.41 を静的リンク。各アーキテクチャの実機でビルド。
- main `4817ebf` の CI: Release 52525114194、CI 52525114246、どちらも成功。公開の段階は実行されていない。
- 実 Paper での測定は 90 行（`benchmarks/f9a12/traffic.jsonl`）。壊れたデータ 0、差分の失敗 0。

## 公開済みリリースへの追補（2026-12-30）

どちらのリリースも、第三者の著作権表示とライセンス文、FCN-S 自身の LICENSE を付けずに公開していた。

| | v1.0.0-rc1 | v1.1.0-rc1 |
|---|---|---|
| 公開日（UTC） | 2026-12-10 | 2026-12-15 |
| ビルド（`go version -m`） | go1.27.4、`CGO_ENABLED=0`、`d410dd6` | go1.27.4、`CGO_ENABLED=0`、`b329e10` |
| 外部モジュール | `gopkg.in/yaml.v3` v3.0.1 だけ | 同じ |
| glibc、libgcc、libdeflate | 含まない | 含まない |
| 追加したファイル | `THIRD-PARTY-LICENSES.txt` | `THIRD-PARTY-LICENSES.txt` |
| その SHA-256 | `253ac6e494854d0235bd1ef0a0fb5c9621cfd1e881cb01cf8e6d8821dd4ce16f` | `7a6bc161c952b41c7fdd655d751d6dda4ee4758c398df57eb496c542e34655cb` |

- 収録: FCN-S（MIT）、Go 1.27.4 の LICENSE と PATENTS、Go 標準ライブラリ内の第三者コードの表示（Sun、Cephes、Inferno、Rijndael、SLEEF など 23 ファイル分）、yaml.v3 の LICENSE と NOTICE、Apache License 2.0 の全文。
- **ソース提供の義務**: 含まれるものの中に GPL、LGPL、MPL など、ソースの提供を求めるライセンスは見つからなかった。glibc を含まないため、glibc のソースは不要と判断した。
- 確認方法: 実物のバイナリのビルド情報、記号、文字列、プログラムヘッダーを調べ、同じ構成でコンパイルされる 1,053 ファイル（4 バイナリ × 2 版の合計）の著作権表示を集めた。
- 変更前後: バイナリ 4 つと `SHA256SUMS` は、ID、ハッシュ、更新日時とも同じ。タグとコミットも同じ。本文は元の文を残して末尾に追補を足した。`SHA256SUMS` は変えていないので、新しいファイルは載っていない（ハッシュは本文に記載）。

## 残っている問題

1. **追補で過去の不備がすべて解消したとは言えない。** 2026-12-30 より前にダウンロードされた複製には表示がない。
2. **main の v3 配布物にも漏れがある（未修正、2026-12-30 に発見）。** Go 標準ライブラリ内の第三者コードの表示（Inferno の MIT 表示、Rijndael など）と Go の PATENTS が `THIRD-PARTY-LICENSES.txt` に入らない。12 月 29 日の監査はモジュール単位の LICENSE しか見ておらず、見落としていた。未公開。直すまで正式リリースも事前リリースも出さない。
3. 照合の相手は、リンクするモジュール、Go 標準ライブラリ、FCN、Hysteria、Chromium の BBR だけ。想定していない出典は見つけられない。
4. 表示の収集は「copyright」「permission」などの語の検索による。表示のない流用は見つけられない。
5. 正式リリースの条件のうち、監査結果の承認、公式 Java クライアント、統合版の実ログイン、数日間の運転、実プレイヤー 7 日間の測定が未達。第三者によるセキュリティ監査も未実施。

## 追記

### 2026-12-30: ライセンス管理の自動化（F9A14）

「残っている問題」2 の表示漏れを直し、手書きの文書をやめて、ビルドの実物から集めて台帳と照合する方式に変えた。仕組みと限界は [docs/LICENSING.md](../LICENSING.md)（英語）。
対象は 4 構成（amd64 / arm64 × libdeflate あり / なし）。配布するのは libdeflate ありの 2 つ。

**配布物に加わった表示**

- Go の PATENTS、Go 標準ライブラリ内の表示（Inferno、Rijndael、Sun、Cephes、SLEEF、fiat-crypto）、Go に同梱の x/crypto、x/net、x/sys、x/text の LICENSE と PATENTS
- libgcc の著作権表示と GCC Runtime Library Exception（以前は一文で触れるだけだった）、Apache License 2.0 の全文
- 表示がソースに無い、または出所だけが書かれていたもの: Unicode、curve25519-dalek、ecGFp5、BoringSSL、Zstandard、Snappy、mgo/bson、RFC 9000 のコード片（IETF Trust）
- 書庫の形を変えた。プログラム単体ではなく `fcns-linux-ARCH.tar.gz` とし、表示が必ず一緒に渡るようにした。glibc を差し替えて作り直すためのソース一式（`fcns-source.tar.gz`、`libdeflate-source.tar`）も付ける

**未解決 1 件（公開を止めている）**

Go の CRC-32（amd64、`hash/crc32/crc32_amd64.s`）の 7 つの定数は「Linux kernel から取った」と書いてある。元のファイル `crc32-pclmul_asm.S` は GPL-2.0（Xyratex）。周りのコードは Intel の論文に基づく（Go CL 14080）。
7 つとも CRC-32 の多項式から計算して同じ値になることを確かめた。計算で決まる数値であり、創作的な選択ではないと考える材料になるが、それで足りるかは法律の問題なので、所有者の判断を待つ。
FCN-S が持ち込んだものではなく、CRC-32 を使う Go プログラムに共通する。

**調べて解決したもの**: Go の SHA-512（arm64）は「Linux Kernel に基づく」と書いてあり、元の `sha512-ce-core.S` は GPL-2.0（Linaro）。Go の追加時のコミット `4381c61`（CL 180257）に
「Contributed under the Go License with permission of Linaro」とあり、カーネル側の作者もレビューしている。この記録に基づき、Go の LICENSE で足りると判断した。許可そのものを Linaro に確かめてはいない。

**公開済みの v1.0.0-rc1 と v1.1.0-rc1 について新たに分かったこと**

同じ日の追補では足りていなかった。記号を調べた結果、上の CRC-32 の処理は公開済みの amd64 バイナリにも入っている（arm64 の SHA-512 も入っているが、こちらは解決済み）。Go の Unicode の表も入っているが、追補した `THIRD-PARTY-LICENSES.txt` に Unicode の
ライセンス文は無い。Release には手を加えていない。

**この記録の訂正**: 上の「確認方法」の語による検索では、「derived from」のように出所だけを書いたコードは見つからない。今回の最初の検索条件でも 5 件（ecGFp5、ML-DSA、mgo/bson、CRC-32 の定数、Hacker's Delight）を落とし、
約 300 件の注釈を読んで見つけて条件を広げた。まだ残っている可能性がある。

**失敗することの確認**: `scripts/licenses_test.py` が、正しい配布物と台帳をわざと壊して、狙った理由で止まることを CI のたびに確かめる。加えて、実際の CI に壊れた変更を流した（統合せずに閉じた）。

| 壊し方 | Release の実行 | 結果 |
|---|---|---|
| 書庫から `THIRD-PARTY-LICENSES.txt` を抜く（PR 5） | 52723174703 | `bundle` が「THIRD-PARTY-LICENSES.txt is missing」で失敗、`check` と `publish` は実行されず |
| `internal/bbr/LICENSE.chromium` を消す（PR 6） | 52723178839 | `bundle` が「licence text changed or missing」で失敗、同上 |

台帳の確認者は Claude で、法律家ではない。所有者による承認欄は空のままで、空の間は CI が公開を拒む。
