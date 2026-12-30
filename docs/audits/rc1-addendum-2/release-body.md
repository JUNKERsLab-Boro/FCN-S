<!-- Draft. Not published. To be appended to the text of v1.0.0-rc1 and v1.1.0-rc1, which stays as it is. DATE: the day of publication. -->

---

**Second addendum, DATE: two more notices and a correction**

`THIRD-PARTY-LICENSES.txt`, added on 2026-12-30, was not complete. `THIRD-PARTY-LICENSES-ADDENDUM-2.txt` adds what a second check found missing:

- the Unicode License V3, for the Unicode tables in Go's standard library;
- the licence of mgo/bson (BSD-2-Clause), from which `gopkg.in/yaml.v3` copied code.

Correction for the `linux/amd64` binaries: the first file says that no component under the GPL was found. They contain the CRC-32 code of Go's standard library. Go distributes it under its BSD licence, but it credits the Linux kernel (GPL-2.0) with its constants and resembles the kernel's code. Whether this has consequences is not settled.

The binaries, `SHA256SUMS`, `THIRD-PARTY-LICENSES.txt`, the tag and the commit are unchanged. `SHA256SUMS` does not list the new file; its SHA-256 is `e9821512e66b7a3e3d8fc6273118f002fac7c6969ff527684fc47fe60a581dae`. If you passed the binaries on, please add both files. This is not a legal opinion that everything is now settled.

第2の追補（DATE）: 先に追加した `THIRD-PARTY-LICENSES.txt` には、Unicode と mgo/bson のライセンス表示が不足していました。`THIRD-PARTY-LICENSES-ADDENDUM-2.txt` で補います。また、`linux/amd64` のバイナリに含まれる Go 標準ライブラリの CRC-32 の処理は、Linux カーネル（GPL-2.0）のコードと似ており、扱いは未解決です。バイナリ、`SHA256SUMS`、既存の表示ファイル、タグ、コミットは変更していません。
