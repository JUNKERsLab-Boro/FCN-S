# FCN v4 の既知の問題と FCN-S（S8F4）

FCN の F4R7 で修正・確認された 14 項目（FCN リポジトリの `F4R7_REPORT.md`、コミット 88387d2）と、
S8F4 の依頼にある重点項目について、FCN-S の gateway／origin（`internal/relay`、`internal/wire`、`internal/mc`）を照合した結果。
FCN-S は FCN のコードを使っていないため、同じ不具合をそのまま引き継いではいない。ここでは同じ種類の問題がないかを確認した。

| # | 項目 | FCN-S の状態 | 根拠（コード・テスト） |
|---|---|---|---|
| 1 | 整数オーバーフロー | 問題なし（確認済み） | メッセージ長は uint32 のまま `MaxPayload`（8 MiB + 64）と比較してから確保（`wire.Reader.Next`）。Minecraft の VarInt は 5 バイトまでで、負の値はエラー。フレーム長は 3 バイト・2,097,154 B まで（`mc.ReadFrame`、`readFrameKeep`）。REF の長さは取り出したデータの長さと照合。スナップショットと known ファイルは件数×サイズとファイル長が一致する場合だけ読む |
| 2 | ハンドシェイクの停滞 | 対策済み（テストあり） | 両側ともハンドシェイク全体に期限（既定 10 秒、`Handshake` 設定）。origin は、クライアントの最初のフレームが期限内に来なければ素通しで中継を始める。`TestHandshakeStallDropped`、`TestClientWithoutHandshake`（修正前は 90 秒止まっていた不具合を、開発中に発見して修正） |
| 3 | メモリ保持・リーク | 対策済み | 受信メッセージは毎回、必要な長さだけ新しく確保する（大きなバッファの一部を保持しない）。gateway の待ち行列（既定 8 MiB／接続）と origin の参照保留（既定 4 MiB／接続）に上限。known 集合は件数に上限（既定 100 万件、16 B キー）。RAM キャッシュはバイト数で上限 |
| 4 | 接続数の無制限増加 | 対策済み（テストあり） | gateway・origin とも同時接続数に上限（既定 64）。ハンドシェイク中の接続も数える。`TestConnectionLimit` |
| 5 | ロック競合 | 問題なし（確認済み） | 接続一覧のロックは追加・削除の間だけ。ダイヤルはロックの外。キャッシュの読み出しはストアのロックの外でディスクを読む。race 検出付きの並行テスト（`TestConcurrentSessions`、ストアの `TestConcurrentAccess`） |
| 6 | GOAWAY などの終了処理 | 方式が異なる | 1 プレイヤー 1 接続で多重化しないため、GOAWAY は不要。正常終了は CLOSE メッセージ（以後アプリケーションデータなし）。origin は CLOSE を送ったあとも、gateway の WANT に最大 10 秒応える。異常時は接続を閉じ、相手は EOF または認証エラーで終了する。`Close(grace)` は受付を止め、猶予時間まで待ってから残りを閉じる |
| 7 | 不正フレームの処理 | 対策済み（テストあり） | 未知のメッセージ種別、長さの合わない REF／DATA、鍵と内容の合わない DATA は接続を閉じる。改ざんされたメッセージは HMAC で拒否（`TestTamperedMessageRejected`）。Minecraft として解釈できないデータは、消費せずに素通しへ切り替える（`TestUnparsableStreamRelayedUnchanged`） |
| 8 | 高エントロピーデータによるキャッシュ汚染 | 構造上起きない | キャッシュするのは、プロトコル 774 の play 状態にあるチャンクパケット（0x2c）だけ（許可リスト）。Encryption Request を見たら、その接続は以後すべて素通し。状態確認の ping や他のバージョンも素通し（`TestStatusAndOtherVersionsPassThrough`） |
| 9 | Minecraft ログイン情報のキャッシュ | 構造上起きない（テストあり） | Login・Configuration 状態のパケットはキャッシュ対象外。クライアント→サーバー方向は一切キャッシュしない（forwarding データを含む）。`TestLoginAndConfigNeverCached` |
| 10 | TCP の Head-of-Line Blocking | プレイヤー間では起きない。1 人の中では残る | プレイヤーごとに別の TCP 接続を使う。キャッシュの欠落（WANT）で待つのは、その接続だけ。1 本の TCP の中でパケットの順序を変えられない制約は v4 と同じで、1 Mbps での読み込み中の遅延は Paper の送信速度で抑える必要がある（FCN の R8V3） |
| — | F4R7 #4 グループ展開時のバッファ保持 | 該当なし | FCN-S にはグループ圧縮がない |
| — | F4R7 #9 失敗時のキャッシュ喪失 | 該当なし | キャッシュはディスクにあり、接続ごとには持たない。gateway・origin の再起動後も使える（`TestGatewayRestartKeepsCache`、`TestBothRestartKeepReferences`） |
| — | F4R7 #13 認証 | より厳しい | 事前共有鍵が必須（16 バイト以上、権限 0600 以外は起動を拒否）。v4 は origin が gateway を認証する片方向だが、FCN-S は相互認証で、全メッセージに HMAC と連番を付ける |

## キャッシュの信頼性（S8F4 第 3 節）

| 項目 | 対策 | テスト |
|---|---|---|
| gateway と origin の不一致 | origin が参照を送るのは、gateway が保存を確認した（STORED）鍵だけ。gateway に無ければ WANT で取り寄せる。どちらの場合も、gateway は SHA-256 が鍵と一致するデータしか送らない | `TestMissingObjectsAreFetched` |
| 参照先の欠落 | 同上（その接続だけが 1 往復待つ） | 同上 |
| 書き込み途中の強制終了 | レコードは 1 回の書き込み。起動時に壊れた末尾を切り詰め、スナップショット後の追記を走査 | ストアの `TestKillDuringWrites`（SIGKILL）、`TestPackTornTailRecovered` |
| キャッシュファイルの破損 | 読み出しごとに CRC と SHA-256 を検査し、壊れていれば欠落と同じ扱い（WANT） | `TestCorruptCacheNeverSent`、ストアの破損テスト |
| スナップショットの復元失敗 | 検証できないスナップショットは使わず全走査 | ストアの `TestSnapshot*` |
| 容量上限・追い出し | 既存のストアの上限（max_bytes、空き容量の下限、索引件数）。追い出された鍵は次の参照で WANT になる | ストアのテスト |
| ディスク容量不足 | 保存できなければ通常の転送のまま（STORED を送らないので、参照されない） | ストアの `TestFreeSpaceFloor` |
| キャッシュのバージョン変更 | gateway のキャッシュごとに epoch（乱数 16 B）を持ち、origin は epoch が変われば known 集合を空にする。形式の版が違うスナップショットは使わない | `TestNewCacheEpochResetsKnown`、`TestSnapshotOtherVersionIgnored` |
| 同時アクセス | ストアは単一のロックとロック外の読み出し。race 検出付きで確認 | `TestConcurrentSessions`、`TestConcurrentAccess` |
| チャンクの更新 | 内容が変われば鍵も変わるので、古いデータは送られない | `TestChunkUpdateNotStale` |
