# NyanPUI

NyanPUI(にゃんぷい)は、GoLangで作られたサーバーサイドレンダリングを行うプレゼンテーションフレームワークです。 リクエストに対してJavaScriptを実行してHTMLを出力します。

* **JavaScript エンジン**: Goja (ECMAScript 5.1 準拠) – [https://github.com/dop251/goja](https://github.com/dop251/goja)
* **双方向通信**: gorilla/websocket による WebSocket
* **プッシュ通知**: 特定エンドポイントの処理結果を WebSocket で配信
* **定期実行**: `type: "schedule"` による cron 形式の JavaScript ジョブ
* **MCP**: Streamable HTTP、Tool公開、OAuth 2.0 Authorization Code + PKCEに対応
* **CORS**: 通常APIは従来どおり全Originを許可し、MCPは設定したOriginだけを許可

このREADMEは、Version1方針を反映したリポジトリの現行ソースを説明します。配布バイナリを使う場合は、ダウンロードしたリリースと同じタグのREADME・リリースノートを参照してください。現行ソースの機能が過去のバイナリにも含まれるとは限りません。`config.json` の `version` はサービスの表示用設定値で、バイナリの版を判定する値ではありません。

はじめに：[ビルド](#ビルド) → [最小起動例](#quickstart)。公開前に[運用上の前提](#deployment)を確認してください。

## ライセンス

MIT ライセンスです。詳細は [LICENSE.md](LICENSE.md) を参照してください。

## 動作環境

* OS: Windows / macOS / Linux
* 必要に応じて TLS 証明書（.crt）と秘密鍵（.key）を用意してください。

## ディレクトリ構成

```plaintext
.
├── config.json          # システム設定
├── api.json             # API エンドポイント定義
├── html/                # フロントエンドリソース
│   ├── css              # CSS
│   ├── js               # JavaScript
│   └── images           # 画像
├── javascript/          # Goja 用スクリプト
├── main.go              # エントリーポイント
├── logs/                # ログファイル出力先
├── README.md            # 本ファイル
└── NyanPUI              # 実行ファイル
```

<a id="quickstart"></a>
## 最小起動例：HTMLを表示する

[ビルド](#ビルド)した実行ファイル、または対象OS/CPUの[リリース](https://github.com/NyanQL/NyanPUI/releases)を用意します。配布バイナリを使う場合、Goは不要です。実行ファイルのあるディレクトリに新しい `quickstart` フォルダを作り、次の3ファイルを保存してください。

`quickstart/config.json`：

```json
{
  "name": "NyanPUI quickstart",
  "Port": 8009,
  "certPath": "",
  "keyPath": "",
  "javascript_include": [],
  "log": {"EnableLogging": false, "Level": "info"}
}
```

`quickstart/api.json`：

```json
{
  "html": {"html": "./hello.html", "description": "HTMLだけを返す"}
}
```

`quickstart/hello.html`：

```html
<!doctype html>
<html lang="ja"><meta charset="utf-8"><title>NyanPUI</title><h1>Hello, NyanPUI!</h1></html>
```

macOS/Linuxでは次のように起動します。Windowsでは実行ファイルを `.\NyanPUI.exe` に読み替えます。このHTML表示にはJS・画像・共通ライブラリは不要です。

```bash
./NyanPUI --config ./quickstart/config.json --api ./quickstart/api.json
```

ブラウザで `http://127.0.0.1:8009/` を開くと `Hello, NyanPUI!` が表示されます。`curl http://127.0.0.1:8009/` でもHTTP 200のHTMLを確認できます。終了は起動したターミナルで `Ctrl+C` です。

PUIは全インターフェースで待ち受けます。この認証なしの例は信頼できるローカル環境で確認し、外部からの到達を必要に応じてOS・ネットワークで制限してください。公開前の前提は[運用上の前提](#deployment)を参照してください。

## 設定ファイル

NyanPUI は起動時に `api.json` と `config.json` の読み込みパスを指定できます。
指定がない場合は、従来通り実行ファイルと同じディレクトリにある `api.json` / `config.json` を読み込みます。

優先順位は次の通りです。

1. CLI オプション（`--api`, `--config`）
2. 環境変数（`NYAN_API_PATH`, `NYAN_CONFIG_PATH`）
3. 実行ファイルと同じディレクトリのデフォルトファイル

```sh
./NyanPUI
./NyanPUI --api /path/to/api.json --config /path/to/config.json
NYAN_API_PATH=/path/to/api.json NYAN_CONFIG_PATH=/path/to/config.json ./NyanPUI
```

CLI オプションと環境変数には絶対パス、または NyanPUI を起動したカレントディレクトリからの相対パスを指定できます。指定したファイルが存在しない場合、またはディレクトリを指定した場合は起動時にエラーになります。

各 `api.json` 内の `script` / `html` / `paramCheck` / `outCheck` と、`type: "public"` / `type: "include"` の `path` の相対パスは、その定義を書いた `api.json` が置かれているディレクトリから解決されます。MCP endpointはMCP API名から自動的に決まります。
`config.json` 内の `certPath` / `keyPath` / `javascript_include` / `log.Filename` の相対パスは、`config.json` が置かれているディレクトリから解決されます。

起動時のログには、読み込んだ `config.json` / `api.json` の絶対パスと、その指定元（`--api`, `--config`, 環境変数, default）が出力されます。`/css`, `/images`, `/js`, `/favicon.ico` の組み込み静的ファイルは、設定ファイルの場所に関係なく実行ファイルと同じディレクトリの `html/` 配下から配信されます。

パス解決の基準は次の通りです。

| 指定箇所 | 相対パスの基準 |
| --- | --- |
| `--api`, `--config` | NyanPUI を起動したカレントディレクトリ |
| `NYAN_API_PATH`, `NYAN_CONFIG_PATH` | NyanPUI を起動したカレントディレクトリ |
| デフォルトの `api.json`, `config.json` | 実行ファイルと同じディレクトリ |
| `api.json` の `script`, `html`, `paramCheck`, `outCheck`、`public` / `include` の `path` | その定義を書いた `api.json` が置かれているディレクトリ |
| JavaScript の `nyanGetFile`, `nyanSaveFile`, `nyanDeleteFile`, `nyanReadFileB64` | 最上位の API 定義ファイルが置かれているディレクトリ |
| `api.json` の `type: "mcp"` | `path` は指定せず、API名をendpointに使用 |
| `config.json` の `certPath`, `keyPath`, `javascript_include`, `log.Filename` | `config.json` が置かれているディレクトリ |
| `api.json` の `connectURL` | URL 文字列として扱うため相対パス解決なし |
| `/css`, `/images`, `/js`, `/favicon.ico` | 実行ファイルと同じディレクトリの `html/` 配下 |

最上位の API 定義ファイルとは、起動時に `--api`、`NYAN_API_PATH`、またはデフォルトで最初に読み込むファイルです。ファイル名が `api.json` 以外でも同じ扱いです。JavaScript の上記4関数は、多段 `include` のどの API から実行してもこのディレクトリを基準にします。実行ファイルの配置場所やカレントディレクトリには依存せず、絶対パスはそのまま使用します。

従来の `nyanGetFile` / `nyanSaveFile` / `nyanDeleteFile` は実行ファイルのあるディレクトリ、`nyanReadFileB64` はカレントディレクトリを相対パスの基準としていました。最上位の API 定義ファイルと異なる場所を基準にしていたスクリプトは、同じファイルを指すよう相対パスを調整するか、絶対パスを指定してください。

### 設定内のパスに環境変数を使う

次のファイル・ディレクトリのパスでは、`$変数名` または `${変数名}` を起動元の環境変数の値に置き換えます。

| 設定ファイル | 対応項目 |
| --- | --- |
| `api.json` | `script`、`html`、`paramCheck`（互換名 `paramcheck`・`check` を含む）、`outCheck`（`outcheck` を含む）、public / include の `path` |
| `config.json` | `certPath`、`keyPath`、`javascript_include` の各要素、`log.Filename`、`oauth_state_directory` |

たとえば起動前に `export APP_DIRECTORY="/opt/myapp"` と設定し、API定義に `"paramCheck": "${APP_DIRECTORY}/checks/permission.js"` と書くと、`/opt/myapp/checks/permission.js` を使います。展開は設定の読み込み時に一度だけ行い、値に含まれる別の `$変数名` を再展開しません。展開後の相対パスは、その項目を書いたJSONファイルのディレクトリを基準にします。

未設定の変数と空の変数は、どちらも空文字列に置き換わります。`paramCheck`・`outCheck`（互換名も同様）は、省略した場合だけチェックなしとして扱います。指定した値が `null`・空文字列・空白のみの場合や、環境変数の展開後に空になる場合は設定エラーです。チェックを使わない場合は項目を削除してください。従来、空文字列・`null`・空の環境変数でチェックを無効化していた設定は修正が必要です。正式名に有効なパスがあっても、併記した互換名に空値があれば拒否します。数値・真偽値・配列・オブジェクトもパスとしては受け付けません。起動時の設定エラーは起動を中止し、ホットリロード時のエラーは直前の正常な設定を維持します。`${APP_DIRECTORY}/checks/permission.js` の変数部分だけが空なら、結果は `/checks/permission.js` であり、パス全体は空になりません。チェック実行時に対象ファイルが存在しなければエラーになります。

JSON全体を置き換える機能ではありません。説明文、パス以外の値、JavaScriptのファイル操作関数に渡す文字列は対象外です。WebSocketの `connectURL` は従来の `"env:変数名"` を使用します。`.env` は自動では読み込みません。起動済みプロセスに外部からの `export` の変更は反映されないため、環境変数の変更には再起動が必要です。

### config.json

通常のHTTP/HTTPS起動では、`certPath`・`keyPath` は環境変数の展開後の値で判定します。両方を省略するか両方が空文字列ならHTTP、両方にファイルパスがあればHTTPSを使用します。片方だけにパスがある場合、または指定ファイルが存在しない・通常ファイルでない場合は起動エラーです。証明書・秘密鍵の内容が不正な場合もHTTPS起動時にエラーとなり、HTTPへ切り替えません。従来、片方だけ指定してHTTPで起動していた設定は、HTTPを使うなら両方を省略または空に、HTTPSを使うなら両方を正しく指定してください。

以下はTLSとテンプレートライブラリを使う設定例です。証明書のパスは実在するファイルへ置き換えてください。HTTPでの最初の確認には、certPath/keyPathを空文字にした[最小起動例](#quickstart)を使います。

```json
{
  "name": "API サーバー名",
  "profile": "説明文",
  "version": "バージョン",
  "port": 8009,
  "certPath": "path/to/cert.crt",
  "keyPath": "path/to/key.key",
  "javascript_include": [
    "javascript/lib/nyanPlate.js",
    "javascript/lib/nyanPlateToJson.js"
  ],
  "javascript_include_cache": false,
  "mcpClient": {
    "connections": {}
  },
  "APIHotReload": {
    "Enabled": true,
    "Interval": "1s"
  },
  "log": {
    "Filename": "./logs/nyanpui.log",
    "MaxSize": 5,
    "MaxBackups": 3,
    "MaxAge": 7,
    "Compress": true,
    "EnableLogging": false,
    "Level": "info"
  }
}
```


### 共通JavaScriptのキャッシュ

`config.json` の `javascript_include_cache` で、`javascript_include` に指定した共通JavaScriptの読み込み方法を切り替えます。NyanQLと同じ設定名・動作です。

```json
{
  "javascript_include": ["./javascript/lib/nyanPlate.js"],
  "javascript_include_cache": true
}
```

| 設定 | 動作 |
| --- | --- |
| `false` または省略 | 従来どおり、JavaScriptの実行ごとに共通JSを読み込みます。ファイルの変更は次の実行に反映され、読み込めない場合はその実行がエラーになります。 |
| `true` | 起動時に指定順で全ファイルを読み込み、ソース文字列を保持します。ファイルの変更・削除は再起動まで反映されません。起動時に読み込めないファイルがあれば起動を中止します。 |

キャッシュ対象は共通JSのソース文字列だけです。JavaScriptのコンパイル結果・VM・実行結果は共有せず、各実行で新しいVMを作り、共通JSを指定順に評価します。処理の実行順序や同期実行の方式は変わりません。

API本体のJS、`paramCheck` / `outCheck` のJS、HTMLは引き続き実行ごとに読み込みます。この設定はHTTP・JSON-RPC・WebSocket・MCP・`nyanCallMe`・バックグラウンド処理など、共通のJavaScript実行経路に適用されます。相対パスは従来どおり `config.json` のあるディレクトリを基準に解決します。

設定の変更や、有効時の共通JSの更新には再起動が必要です。`api.json` のホットリロードではキャッシュを更新しません。

### HTTP通信のタイムアウト（3製品共通）

`config.json` の `httpTimeouts` で設定します。未指定・`null`・`"0s"` は下記の既定値を使い、無制限にはなりません。

```json
"httpTimeouts": {
  "readHeaderTimeout": "30s",
  "readTimeout": "20m",
  "writeTimeout": "30m",
  "idleTimeout": "5m"
}
```

| 設定 | 既定値 | 対象 |
|---|---|---|
| `readHeaderTimeout` | 30秒 | HTTPヘッダーの受信 |
| `readTimeout` | 20分 | 本文を含むHTTPリクエスト全体の受信 |
| `writeTimeout` | 30分 | HTTP応答の書き込み期限 |
| `idleTimeout` | 5分 | Keep-Aliveで次のHTTPリクエストを待つ時間 |

値は `"30s"`・`"20m"`・`"1h"`・`"500ms"` のような時間単位付き文字列です。負数・空文字列・単位なしの数値・範囲外は設定エラーです。変更の反映には再起動が必要です。

受信時間は「最後にデータを受け取ってから」ではなく受信全体の期限です。通常のHTTP/1では応答期限はヘッダー読込後から進むため、本文受信に20分かかった場合は処理・送信に残り約10分となります。TLSやHTTP/2ではプロトコルに応じた期限の適用になります。タイムアウトは通信を制限するもので、実行中のJavaScriptやDB処理を強制終了する設定ではありません。HTTPステータスが返るとは限らず、接続終了やHTTP/2ストリームのエラーとなる場合もあります。

サイズ上限 `receiveLimits` と時間上限の両方が適用されます。WebSocketへ切り替えた後はHTTPの期限を引き継がず、既存のWebSocket接続管理を使います。ログインやセッションの有効期限には影響しません。前段プロキシや利用側クライアントに短い期限がある場合は、そちらが先に適用されます。

### 受信サイズの上限（3製品共通）

`config.json` の `receiveLimits` で受信上限を `"20MB"`・`"1GB"`・`"2MB"` のような文字列で指定できます。従来の整数によるバイト指定も使用できます。

```json
"receiveLimits": {
  "httpBodyBytes": "20MB",
  "webSocketMessageBytes": "20MB",
  "maxJSONDepth": 64
}
```

| 設定 | 対象 | 未指定・0の場合 |
|---|---|---|
| `httpBodyBytes` | 通常API・JSON-RPC・MCP/OAuth・静的配信等のHTTPリクエスト本文全体 | 20 MB（20 MiB = 20,971,520バイト） |
| `webSocketMessageBytes` | WebSocketの1メッセージ全体。受信接続と `ws_client` の受信の両方 | 20 MB（20 MiB = 20,971,520バイト） |

上限と同じサイズは受理し、超過時はHTTP 413、WebSocketはclose code 1009で拒否します。HTTPはJSON・フォーム・multipart等の本文形式を問わず、`Content-Length` がない場合も読み込んだバイト数で制限します。multipartは添付ファイルだけでなく境界やフォーム項目も含む本文全体、WebSocketは複数フレームを合計したメッセージ単位です。上限超過した本文・メッセージをJavaScriptへ渡しません（WebSocket接続時のチェックはメッセージ受信前に実行されます）。

MCPのHTTP endpointでは、本文の読み取り前にOrigin検証・レート制限・同時実行制限を適用します。OAuth endpointでもOrigin検証は本文の読み取り前に行います。MCPの `verifyAccess` による認証は、本文を解析して `tools/call` で呼び出すToolを特定した後に実行します。JavaScriptの `paramCheck` は受信サイズの検証と必要な本文解析の後に実行します。許可されたOriginへの413応答にもCORSヘッダーを付けます。上限超過時は残りの本文を待たずに応答し、HTTP/1接続は再利用しません。

単位は `B`・`KB`・`MB`・`GB`（`KiB`・`MiB`・`GiB` も可）で、大文字・小文字は区別しません。既定値との整合のため1024倍で換算します（`1MB = 1,048,576` バイト、`1GB = 1,073,741,824` バイト）。前後および数値と単位の間の空白は許可し、単位なしの文字列はバイト数として扱います。負数・小数・不明な単位・空文字列・換算後にint64の範囲外となる値は設定エラーです。0は無制限にはなりません。変更の反映にはサービスの再起動が必要です。この設定はURL・HTTPヘッダー・HTTPクライアントの取得応答・出力本文・MCPのstdioメッセージには適用しません。MCP/OAuthのHTTP本文の従来の固定1 MiB上限はこの設定へ置き換わり、出力・state等の既存上限は維持します。

### 受信JSONの深さの上限

`receiveLimits.maxJSONDepth` は受信JSONのオブジェクト・配列の最大深さです。`receiveLimits` または項目自体の省略・`0`・`null` は64階層を意味します。正の整数を指定するとその値を使い、`256` を超える `512`・`1024` 等も指定できます。負数・小数・文字列・真偽値・int64の範囲外の値は設定エラーとして起動を停止します。無制限にする指定はありません。反映には再起動が必要です。指定値を大きくしても、JSONパーサー自体の制約や受信サイズの上限は維持されます。

最も外側のオブジェクト・配列を1階層と数えます。`{"name":"neko"}` は1、`{"user":{"name":"neko"}}` は2、`{"users":[{"name":"neko"}]}` は3階層です。兄弟要素の数や、文字列内の `{`・`[` は深さを増やしません。JSON-RPC/MCPは `params`・`arguments` を含む受信メッセージ全体で数えます。

通常HTTP API・public API等で解析するJSON本文、JSON-RPC、MCP HTTP、OAuth、WebSocket受信、およびMCP stdioに適用します。`ws_client` はJSONとして成立するテキストに適用し、非JSONテキストとバイナリは従来どおり扱います。通常フォームの文字列・添付ファイル、ローカルの `config.json`・`api.json`、HTTPクライアントの取得応答、出力JSONには適用しません。JavaScriptが文字列を独自にJSON解析する処理もこの設定の対象外です。

上限と同じ深さは受理し、超える入力はオブジェクトへの変換前に拒否します。通常HTTP API・OAuthはHTTP 400、JSON-RPC/MCP HTTPはHTTP 200内のJSON-RPCエラー `-32600`（`id: null`）、MCP stdioは同じエラーを返して次のメッセージを待ちます。WebSocketはclose code 1008で切断します。`ws_client` の切断後は既存の再接続処理に従います。エラーには `JSON nesting depth exceeds limit 64` のように上限を示し、入力本文を含めません。対象入力を使うチェック・本体・Toolは実行しませんが、WebSocket接続時など受信前に完了したチェックはそのままです。

設定を追加しなくても既定の64階層が適用されるため、従来65階層以上の入力を扱っている場合は値を引き上げてください。JSONの重複キー検査は維持し、検査位置のパス文字列はエラー発生時だけ長さを制限して生成します。

### api.json のホットリロード

ルートの `api.json` と、そこからincludeされたすべての `api.json` は既定で1秒ごとに確認され、いずれかの内容が変化した場合にルートから再読み込みされます。`APIHotReload.Enabled` を `false` にすると無効化できます。`Interval` は `500ms`、`1s`、`1m`、`24h` などのGo duration形式で指定し、省略時は `1s` です。0以下または解析できない値は起動エラーになります。

再読み込みではincludeグラフ全体と、すべての `schedule` / `ws_client` 定義を事前検証します。正常な候補だけが一括で公開され、不正な内容の場合は直前の正常な定義を維持します。存在しないinclude候補も監視され、ファイルを作成・修正すると自動復旧します。同じ不正内容のログは状態が変わるまで重複出力しません。

追加、変更、削除は通常API、HTML API、public API、`/nyan`、JSON-RPC、`nyanCallMe`、WebSocket受信処理、pushへ次の処理から反映されます。`schedule` と `ws_client` も動的に開始、更新、停止します。既存のWebSocketサーバー接続は設定変更だけでは切断されません。`ws_client` はscriptまたはdescriptionだけの変更では接続を維持し、`connectURL` の変更時だけ接続先を切り替えます。

### ログ設定（例）

```json
"log": {
  "Filename": "./logs/nyanpui.log",
  "MaxSize": 5,
  "MaxBackups": 3,
  "MaxAge": 7,
  "Compress": true,
  "EnableLogging": false,
  "Level": "info"
}
```

* **Filename**: ログ出力先パス
* **MaxSize**: 1 ファイルあたり最大サイズ (MB)
* **MaxBackups**: ローテーション保持数
* **MaxAge**: 保持日数
* **Compress**: gzip 圧縮 (true/false)
* **EnableLogging**: `true` はファイルへの追記、`false` は標準エラーへの出力（ログ自体は無効化しません）
* **Level**: `debug` / `info` / `warn` / `error`。省略時は `info` で、指定以上の重大度を出力します。不正な値では起動を中止します。変更後は再起動が必要です。

Nyan8・NyanQLと同じく、ログは1行1件のJSON形式で出力します。`time`、`level`、`msg`（処理名）と、処理に応じた項目を記録します。起動時の設定読み込みエラーも標準エラーへ出力し、標準出力はログには使いません。MCPのstdioモードでは標準出力をJSON-RPC応答専用に保ちます。ファイル出力時はアプリケーション・エラーのログが同じローテーション設定を使用し、再起動時にも既存ログを保持します。起動ログは `starting` イベントに `binary_version`、`go_version`、`config_version` を、MCP開始・終了ログは `api` にサーバーの定義名を記録します。

ログ設定を読み込む前の起動失敗では、`debug` を指定できない場合も診断できるよう、`reason` と対象の `file`、取得できる場合はJSONのバイト位置 `offset`・型不一致の `field` / `expected_type` を記録します。設定値やコマンドライン引数の全文は記録しません。

通常の `info` では、起動、設定変更、ジョブ完了、接続状態、警告、エラーを記録します。ジョブ結果は本文ではなく `result_bytes`（結果文字列のバイト数）を記録します。WebSocket接続先は資格情報・パス・クエリ・フラグメントを除いたschemeとhostだけを記録します。リクエスト・WebSocket・Pushの本文、API設定全体、JavaScript全文は自動出力しません。

Nyan8・NyanQLと同じく、全リクエストのURL・ステータス・処理時間を記録するHTTPアクセスログは出力しません。panic時もリクエストのダンプは出力しません。TLSハンドシェイク失敗などHTTPサーバー内部のエラーは、Nyan8と同じ `http_server_error` イベントとしてJSONで記録し、詳細文字列は `debug` 時だけ出力します。

```json
{"time":"2026-09-09T12:00:00+09:00","level":"INFO","msg":"schedule_completed","job":"daily_update","result_bytes":128}
```

エラーは処理名と型、取得できる場合はWebSocket終了コードなどを記録します。`debug` では受信メッセージやPushのバイト数、ジョブの次回実行時刻に加え、**エラー詳細文字列とJavaScriptの `console.log(...)`** を出力します。エラー詳細・consoleメッセージはそれぞれ4096バイトまでとし、改行はJSON内でエスケープします。これらの詳細にはパラメータや認証情報が含まれ得るため、調査時に限って `debug` を使用してください。

## API 定義ファイル (api.json)

各キーがエンドポイント名になります。

API名と設定項目名は大文字・小文字を区別します。例えば `Item` と `item` は別のAPIで、`/Item` と `/item`、`?api=Item` と `?api=item`、JSON-RPCのmethodもそれぞれ対応するAPIを参照します。includeのマウント名・子API名も同じです。

設定項目は記載どおりの表記を使ってください。`paramCheck` と `ParamCheck`、`script` と `Script` は別のキーで、後者をチェックやスクリプトの設定として認識しません。明示的な互換名 `paramcheck`・`check`・`outcheck` は引き続き使えます。`trigger` 内の `type`・`value`、`rateLimit` 内の `requests`・`window` も完全一致で読み込みます。通常APIの未知の項目は無視しますが、MCP・OAuth・includeでの未知の項目を拒否する規則は維持します。

従来、GoのJSONデコードによって `ParamCheck`・`Script` などの表記も受理していました。この表記に依存する設定は、更新前に正式な表記へ修正してください。特に `ParamCheck`・`OutCheck` だけを指定した設定では、更新後にチェックが実行されなくなります。`Type` も `type` として認識しないため、例えば `"Type":"schedule"` と `script` を指定した定義は、種別省略の通常APIとしてHTTPから呼び出せるようになります。API名のURL照合は従来から大文字・小文字を区別しており、この変更で同一視することはありません。この規則は `api.json` とinclude先のAPI定義に適用します。

```json
{
  "html": {
    "script": "./javascript/html.js",
    "html": "./html/index.html",
    "description": "トップページ"
  },
  "test": {
    "html": "./html/test.html",
    "description": "テストページ",
    "push": "notify"
  }
}
```

* **type**: 種別。`api`（または省略）は通常 API、`public` は静的ファイル公開、`ws_client` は WebSocket クライアント、`schedule` は定期実行ジョブ、`include` は別API定義の読込、`mcp` はMCP Server
* **script**: 実行する JavaScript ファイル（空文字列なら HTML のみ返却）
* **html**: HTML ファイルパス
* **path**: `type: "public"` では公開するフォルダ、`type: "include"` では読込先JSON。`type: "mcp"` では指定不可
* **trigger**: `type: "schedule"` で使う実行トリガー
* **paramCheck**: API 実行前に実行する JavaScript ファイル
* **outCheck**: API 出力前に実行する JavaScript ファイル
* **title**: APIの表示名。MCP Toolとして公開する場合はToolのtitleになり、省略時はAPI名を使用
* **description**: 説明文
* **push**: WebSocket で配信するエンドポイント名

省略可能なフィールド: `type`, `script`, `html`, `path`, `connectURL`, `trigger`, `paramCheck`, `outCheck`, `title`, `description`, `push`。MCP専用フィールドは後述します。

`paramCheck` は `paramcheck` / `check`、`outCheck` は `outcheck` の別名でも読み込めます。README では `paramCheck` / `outCheck` を推奨表記とします。

## MCP ServerとOAuth

`type: "mcp"` を複数定義でき、既存のNyanPUI APIをToolとして共有できます。transportは定義ごとに `streamable_http` または `stdio` のどちらか1つです。Streamable HTTPはstatelessで、MCP protocol version `2025-11-25` と `2025-06-18`、`initialize`、`ping`、`tools/list`、`tools/call` に対応しています。

Streamable HTTPを利用するMCPクライアントには、利用するサーバーの公開URLとMCP API名に対応するendpointを登録します。MCP API名が `server_mcp_http` の場合、URLは次の形式です。

```text
https://example.com/server_mcp_http
```

`example.com` は利用するサーバーのドメインに置き換えてください。OAuth認証を有効にする場合は、JavaScript hookで認証・認可の処理を実装します。

### MCP設定例

次はMCPとOAuthの設定構造を示す例です。参照するJavaScriptは用途に合わせて用意してください。`nyanpui:read` はscopeの例であり、アプリケーションで必要な権限に合わせて設定します。

```json
{
  "sample/json": {
    "type": "api",
    "script": "./javascript/sample_json.js",
    "paramCheck": "./javascript/mcp_sample_input.js",
    "outCheck": "./javascript/mcp_sample_output.js",
    "title": "疎通確認データを取得",
    "description": "固定JSONを返します。",
    "securitySchemes": [
      {"type": "oauth2", "scopes": ["nyanpui:read"]}
    ],
    "annotations": {
      "readOnlyHint": true,
      "destructiveHint": false,
      "openWorldHint": false
    }
  },
  ".well-known/oauth-authorization-server": {
    "type": "api",
    "description": "Authorization Server Metadata"
  },
  ".well-known/oauth-protected-resource/server_mcp_http": {
    "type": "api",
    "description": "Protected Resource Metadata"
  },
  "oauth/authorize": {
    "type": "api",
    "script": "./runtime/oauth_policy.js"
  },
  "oauth/token": {
    "type": "api",
    "script": "./runtime/oauth_policy.js"
  },
  "oauth/register": {
    "type": "api",
    "script": "./runtime/oauth_policy.js"
  },
  "oauth/verify_access": {
    "type": "api",
    "script": "./runtime/oauth_policy.js",
    "scopes": ["nyanpui:read"]
  },
  "server_mcp_http": {
    "type": "mcp",
    "transport": "streamable_http",
    "protocolVersions": ["2025-11-25", "2025-06-18"],
    "allowedOrigins": ["https://chatgpt.com", "https://platform.openai.com"],
    "redirectURIAllowedPrefixes": ["https://chatgpt.com/connector/oauth/"],
    "rateLimit": {"requests": 120, "window": "1m"},
    "maxConcurrent": 8,
    "oauth": {
      "authorizationServerMetadata": ".well-known/oauth-authorization-server",
      "protectedResourceMetadata": ".well-known/oauth-protected-resource/server_mcp_http",
      "authorize": "oauth/authorize",
      "token": "oauth/token",
      "register": "oauth/register",
      "verifyAccess": "oauth/verify_access"
    },
    "tools": ["sample/json"]
  },
  "server_mcp_stdio": {
    "type": "mcp",
    "transport": "stdio",
    "tools": ["sample/json"]
  }
}
```

### MCPサーバー定義フィールド

`type: "mcp"` の定義で使用できるフィールドは次のとおりです。ここに通常API用の `script`、`path`、`resource` などを指定すると起動時にエラーになります。

| フィールド | 必須 | 内容 |
| --- | --- | --- |
| `type` | 必須 | `mcp` を指定 |
| `transport` | 必須 | `streamable_http` または `stdio` |
| `protocolVersions` | 省略可 | 対応するMCP protocol versionの配列。指定可能なのは `2025-11-25` と `2025-06-18`。省略時は両方に対応 |
| `allowedOrigins` | Streamable HTTPで必須 | HTTPS originの配列。schemeとhostだけを指定し、path、query、fragmentは含めない |
| `redirectURIAllowedPrefixes` | OAuth使用時に必須 | 許可するHTTPS redirect URI prefixの配列。各prefixは `/` で終える |
| `rateLimit` | 省略可 | 接続元ごとの呼出し制限。`requests`は1〜10000、`window`は1秒〜24時間のGo duration形式 |
| `maxConcurrent` | 省略可 | MCPのHTTP endpointへのPOSTリクエストの同時処理数。1〜256。省略時または0は16 |
| `oauth` | 省略可 | OAuthで使用する通常APIの参照。詳細は後述 |
| `tools` | 必須 | Toolとして公開する通常API名の配列。1件以上必要 |
| `instructions` | 省略可 | MCPの `initialize` 応答に含めるサーバー利用説明 |

`streamable_http` のendpointはMCP API名から自動生成されます。`stdio` では `allowedOrigins` は不要で、OAuthは使用できません。

`maxConcurrent` はHTTP endpointごとに、本文受信から応答処理までを対象とします。`tools/call` に加え、`initialize`、`ping`、`tools/list` などのPOSTリクエストも含み、上限超過時はHTTP 503を返します。`stdio` には適用しません。

### MCP Toolとして参照する通常API

`tools` に指定できるのは、`type: "api"` またはtypeを省略した通常APIです。参照先には実在する `script` が必要で、Toolの情報は次のフィールドから生成されます。

| 通常APIのフィールド | MCP Toolでの用途 |
| --- | --- |
| API名 | Toolの `name`。`title` 省略時のtitleにも使用 |
| `title` | Toolの `title` |
| `description` | Toolの `description` |
| `paramCheck` | 実行前チェック。ファイル内の `nyanInputSchema` を入力JSON Schemaとして使用 |
| `outCheck` | 出力前チェック。ファイル内の `nyanOutputSchema` を出力JSON Schemaとして使用 |
| `securitySchemes` | OAuthなど、Toolが必要とするsecurity scheme |
| `annotations` | `readOnlyHint`、`destructiveHint`、`idempotentHint`、`openWorldHint` などのTool annotation |
| `script` | `tools/call` で実行するJavaScript |

OAuthを有効にしたMCPで公開する各Toolは、`securitySchemes` の定義に1件以上の `scopes` が必要です。指定したscopeは、後述する `verifyAccess` APIの `scopes` に含まれている必要があります。

`tools/call` は、入力JSON Schema検証 → `paramCheck` → 本体スクリプト → `outCheck` → 出力JSON Schema検証の順で処理します。出力JSON Schema検証は、スキーマがあり、応答の `status` が400未満の場合に行います。Streamable HTTPとstdioのどちらでも、指定したチェックスクリプトを実行します。チェックの成功条件は通常APIと同じ `success: true`（`status` は200〜599の整数）です。拒否・不正なチェック結果・例外はMCP Toolの `isError: true` 応答となり、`paramCheck` の拒否時は本体を実行せず、`outCheck` の拒否時は本体の結果を返しません。

MCPの本体結果を返す際、`structuredContent` に相当するJSONオブジェクトの最上位に真偽値の `success: false` があれば、業務上の失敗として `isError: true` を返します。失敗理由などの元の結果は `content` のtextと `structuredContent` に保持します。HTTP・stdioで同じ判定を行います。
`success: true`、省略、文字列の `"false"`、`null`、数値、入れ子にある `success: false` は、この条件ではエラーにしません。入力・出力チェック、スキーマ検証、実行エラーなどの既存の判定は引き続き適用します。失敗結果をスキーマ検証で許可したい場合は、その結果形式も出力スキーマに含めてください。

HTTP応答形式 `{status, contentType, headers, body}` を使う場合、判定対象はJSONとして解析された `body` の最上位です。応答の `status` が400以上なら、`body.success` にかかわらず従来どおり `isError: true` になります。業務上の失敗を表すフラグを追加しても、出力スキーマを検証する条件は従来どおり応答の `status` が400未満の場合です。

MCP用のチェックファイルにも、スキーマ宣言に加えて `{success, status, result}` のチェック結果が必要です。スキーマを宣言するだけではチェックに成功しません。

チェックでは、本体と同じ `nyanAllParams` の引数、`mcp_principal`、`mcp_tool` を参照できます。`outCheck` の `nyan_output.body` にはToolの応答本文となるJSONを表す文字列が入ります。`nyan_mode: "checkOnly"` を引数に渡した場合は、入力JSON Schema検証後に `paramCheck` の結果だけを返し、本体・`outCheck`・出力JSON Schema検証を実行しません。`nyan_mode` は任意の文字列プロパティ（許可値は空文字列と `checkOnly`）として入力スキーマへ自動追加し、`tools/list` と実行時検証で共用します。`additionalProperties: false` の場合も指定できます。他の必須項目・型の制約は維持します。入力チェック未設定時はToolエラーです。

最上位の入力スキーマが同一リソース内の `$ref`（例：`#/$defs/Input`、ローカルアンカー）を使う場合は、参照の連鎖をたどって入力全体に適用するスキーマにも `nyan_mode` を追加します。公開用の参照先を複製するため、同じ定義を子オブジェクトに使っていても、その子の許可項目は増えません。`$anchor`・`$dynamicAnchor` は元の定義に保持し、複製先では再宣言しません。子の `$dynamicRef` による再帰検証も元の定義を使用します。必須項目・型・その他の追加項目の禁止は維持します。Version1では、参照先が `$id` を持つ埋め込みリソース、Draft-04で `id`（アンカーを含む）を持つ定義や、`allOf` 等の合成先への自動追加は対象外です。それらを使う場合は、入力全体を検証する各スキーマで `nyan_mode` を明示的に許可してください。外部 `$ref` は引き続き使用できません。

### OAuth設定フィールド

`oauth` を指定する場合は `transport: "streamable_http"` が必要です。各値には役割を担当する通常API名を指定し、同じAPIを複数の役割で共有することはできません。Metadata用の2つを除き、参照先には実在する `script` が必要です。

| フィールド | 必須 | 内容 |
| --- | --- | --- |
| `authorizationServerMetadata` | 必須 | Authorization Server Metadataを返すAPI |
| `protectedResourceMetadata` | 必須 | Protected Resource Metadataを返すAPI |
| `authorize` | 必須 | 認可endpointのAPI |
| `token` | 必須 | token endpointのAPI |
| `register` | 必須 | Dynamic Client Registration API |
| `verifyAccess` | 必須 | access tokenを検証するAPI。この通常APIの `scopes` にMCPで許可する重複のないscopeを1件以上指定 |

HTTP endpointは `/server_mcp_http` になり、`/?api=server_mcp_http` でも呼び出せます。公開URLはrequestのschemeとHostから生成するため、固定domain、`path`、`resource` は設定しません。Toolの名前、説明、schema、security scheme、annotation、実行scriptは参照先の通常APIから解決されます。

stdioは次のように起動します。stdoutはJSON-RPC専用で、HTTP listener、OAuth、background処理、hot reloadは起動しません。

```sh
./NyanPUI --mcp-server server_mcp_stdio --api /absolute/path/to/api.json --config /absolute/path/to/config.json
```

### OAuthの責務と状態保存

Goの `main.go` はMCP/OAuthのHTTP受付、request由来URL生成、JavaScript hook呼出し、hookの結果に基づく処理の許可・拒否と応答を担当します。安全な状態ファイル操作やパスワードハッシュなどの汎用ヘルパーも提供します。ユーザー認証、PKCE検証、認可コードの一回限り消費、access tokenの発行・検証は参照先APIのJavaScript側の責務です。JavaScriptファイル名は固定されません。

`oauth` から参照する通常APIにも `paramCheck` と `outCheck` を指定できます。例えば、MCP定義で `"token": "oauth/token"` と指定した場合、参照先は次のように設定します。

```json
{
  "oauth/token": {
    "type": "api",
    "script": "./runtime/oauth_policy.js",
    "paramCheck": "./runtime/check_token_request.js",
    "outCheck": "./runtime/check_token_response.js"
  }
}
```

`authorize`・`token`・`register` は `paramCheck` → 本体スクリプト → `outCheck` の順で実行します。チェックの成功条件は通常APIと同じ `success: true`（`status` は200〜599の整数）です。`paramCheck` が拒否すると本体を実行せず、`outCheck` が拒否すると本体の結果を返しません。チェック拒否時のOAuth用HTTP endpointでは通常HTTPと同じく、チェック結果の `{success, status, result}` をJSONで返し、HTTPステータスに `status` を使用します。

Metadata用の2つのAPIも `paramCheck` → Goが生成するメタデータ → `outCheck` の順で処理します。OAuth・Metadata endpointへの `OPTIONS` はHTTP 204を返し、チェックと本体を実行しません。MCP内部から呼び出す `verifyAccess` も前後のチェックを実行し、拒否・不正なチェック結果・例外は認証失敗として扱います。この場合はMCPへのリクエストにHTTP 401で応答し、Toolを実行しません。

`nyan_mode=checkOnly` は通常APIと同様に、`paramCheck` の結果だけを返し、本体・メタデータ生成・`outCheck` を実行しません。`paramCheck` がなければHTTP 500、不正なモードならHTTP 400です。モードは本文をクエリより優先し、重複指定は不正として扱います。MCP内部の `verifyAccess` は呼び出し元の実行モードを引き継がず、前後チェックと認証本体を最後まで実行します。認証に失敗した場合はHTTP 401でToolの実行を止めます。

各チェックでは本体と同じOAuth用パラメータやリクエストヘッダーを参照できます。`outCheck` の `nyanAllParams.nyan_output` は通常APIと同じ形式で、実際に返すOAuth応答を検査できます。`verifyAccess` では、検証スクリプトが返した `authenticated` / `allowed` や `principal` を含む結果のJSON本文が対象です。

OAuthでの `nyanSetCookie` は、内部の `nyanCallMe` による設定も含めて一旦保留し、前後チェックと本体処理が通過した場合に応答へ反映します。出力チェックの拒否・例外で、本体が設定したCookieが送信されることはありません。HTTPの `checkOnly` が成功した場合は、入力チェックで設定したCookieだけを反映します。ファイルやサーバーメモリへの保存など、実行済みの副作用は取り消しません。

OAuthのPOST本文はチェック前に解析します。不正なJSON・フォーム、本文の読み取り失敗はHTTP 400、`receiveLimits.httpBodyBytes`（未指定時20 MB）を超える本文はHTTP 413で拒否し、チェック・本体を実行しません。`nyan_mode=checkOnly` でもこのHTTP入力検証を行います。

OAuth用APIのチェックとMCP Toolのチェックは、それぞれの参照先APIの設定に従って実行します。OAuth用APIにチェックを指定しても `push` は実行せず、汎用JSON-RPCからの呼び出し制限も変わりません。

状態保存rootは `config.json` の `oauth_state_directory` で指定します。実際の保存先はその下のMCP API名ごとに分離されます。未指定時はMCP定義元の `oauth-state/MCP API名` です。

`nyanOAuthList` は、書き込み中断で残った `.nyanpui-oauth-*.tmp` を一覧から除外します。除外するのは通常ファイルで、既存の権限検査に合格するものだけです。シンボリックリンク、ディレクトリ、不適切な権限のファイルは引き続きエラーになります。この命名規則に一致しない `.json` 以外のファイルもエラーになります。一時ファイル自体は削除しません。

OAuthのJavaScript hookでは、`nyanArgon2idHash(password)` でパスワードハッシュを生成し、`nyanArgon2idVerify(password, encodedHash)` で照合できます。生成設定は従来のまま、検証はNyanQLと同じ有限範囲へ広げています。詳細は以下を参照してください。

ハッシュの再生成・保存は自動では行いません。将来、生成設定を変更して既存ハッシュを更新する場合は、検証成功後に入力されたパスワードから再生成し、JavaScript側で保存してください。ログインの許可・拒否や更新の判断もJavaScript側で行います。

### OAuth hookの入出力と状態ヘルパー

hookの本体は `nyanAllParams` を参照します。通常APIの業務パラメータと異なり、OAuthのquery/form/bodyは以下のフィールドに分かれます。

| 入力 | 内容 |
|---|---|
| `oauth_hook` | `oauthAuthorize`・`oauthToken`・`oauthRegister`・`oauthValidateAccessToken` 等の役割 |
| `oauth_api` / `mcp_api_name` | hookのAPI名／MCPサーバーのAPI名 |
| `issuer` / `resource` | リクエストから生成した公開URL |
| `method` / `request_path` / `path` | HTTPメソッド／受信パス／hookの正規パス |
| `query` / `form` | クエリ／フォーム。各項目の値は文字列配列。formはフォームPOSTで設定 |
| `body` | JSON POSTを解析した値。通常APIのように各項目を最上位へ展開しない |
| `headers` / `cookies` | ヘッダー値の配列／Cookie値の文字列を持つオブジェクト |
| `authorization` | Authorizationヘッダー文字列 |
| `scopes` / `redirect_uri_allowed_prefixes` | 設定で許可したscope／redirect URI prefix |
| `tool` / `required_scopes` | verifyAccess呼出し時のTool名／要求scope |
| `state_directory` | このMCPサーバー用の状態保存先 |

authorize/token/registerは、JSON化できるオブジェクトを返すか、`{status,contentType,headers,body}` でHTTP応答を指定します。例えば `({status:400,contentType:"application/json",body:{error:"invalid_request"}});` はHTTP 400のJSON応答です。statusを指定しない通常オブジェクトはHTTP 200のJSONとなります。OAuthの本体結果はオブジェクトで返してください。JSON文字列を返すと文字列自体がJSON化されるため、オブジェクトとは異なります。

verifyAccessはHTTP応答ではなく認可の判断を返します。`({authenticated:false});` は拒否、実際のtoken・期限・resource・scope検証に成功した場合にだけ `({authenticated:true,principal:{id:"確認済みユーザーID"}});` のように返します。`allowed` という真偽値も使用でき、両方ある場合はallowedが優先されます。この検証を省略して固定の成功を返さないでください。Go側はhookの判断を用いるため、scopeの内容を検証するのもhookの責務です。チェック用の `{success,status,result}` とは別の返却形式です。

状態保存には次のヘルパーを使えます。キーは `tokens/example.json` 等、状態保存root内の相対パスで拡張子は `.json` とします。root外への参照やシンボリックリンクは拒否します。

| 関数 | 戻り値・処理 |
|---|---|
| `nyanOAuthRead(key)` | JSONの文字列。存在しなければ空文字列 |
| `nyanOAuthWrite(key, jsonText)` | JSON文字列を保存しtrue。1 MiB以下で重複キーのないJSONが必要 |
| `nyanOAuthDelete(key)` | 削除してtrue。存在しなくても成功 |
| `nyanOAuthConsume(key)` | 読取と削除を同じプロセス内で排他実行し、JSON文字列を返す。存在しなければ空文字列 |
| `nyanOAuthList(namespace)` | namespace直下のJSONキーの配列。namespaceは英数字・`_`・`-`の1〜64文字 |

その他のI/O・形式・権限エラーはJavaScript例外です。Unix系では状態ディレクトリを0700、ファイルを0600で作成し、広すぎる権限の既存ファイルを拒否します。保存先は公開フォルダや配布物に含めず、有効期限の判定・期限切れの削除・バックアップはアプリケーション側で管理してください。

### Argon2idハッシュの生成と検証

`nyanArgon2idHash(password)` と `nyanArgon2idVerify(password, encodedHash)` の計算・検証条件はNyanQL・Nyan8・NyanPUIで共通です。

新規生成は従来どおり `m=65536,t=3,p=2`（メモリ64 MiB）、ソルト16バイト、ハッシュ32バイトです。生成するパスワードは1〜4096バイト。ランダムなソルトを使うため、同じパスワードでも生成するハッシュ文字列は通常異なります。

検証では、ハッシュに記録された条件を使い、以下の範囲を受け付けます。新規生成の設定とは独立しています。

| 項目 | 検証で許可する範囲 |
|---|---|
| アルゴリズム・バージョン | Argon2id、v=19 |
| メモリ量 `m` | 65536〜262144 KiB（64〜256 MiB） |
| 反復回数 `t` | 3〜10 |
| 並列度 `p` | 1〜16 |
| ソルト長 | 16〜64バイト |
| ハッシュ長 | 16〜64バイト |
| 検証パスワード長 | 4096バイト以内（UTF-8文字列のバイト数） |

正しいパスワードなら、例えば `t=4` や `p=1` で生成されたハッシュも検証できます。条件の数字だけを書き換えたハッシュを受理するという意味ではありません。

PHC文字列は `$argon2id$v=19$m=65536,t=3,p=2$ソルト$ハッシュ` の形で、パラメータは `m,t,p` の順序、符号・先頭ゼロのない10進整数とします。余分な文字・空白・項目は拒否します。ソルトとハッシュはパディングなしの標準Base64で、改行・Base64URL・非正規の末尾ビットを拒否します。

検証関数は一致時に `true`、不一致・不正形式・範囲外・長すぎるパスワードでは `false` を返します。検証時の空文字列は従来どおり照合対象にできますが、生成関数は空パスワードを拒否します。引数の省略・型変換に関する既存のJavaScriptラッパーの仕様は今回変更していません。

形式・上限の検査はArgon2計算前に行い、1プロセス内の生成・検証を合わせて同時2件までに制限します。枠が埋まっている場合、有効な入力の計算は待機します。記録された `m` や `t` が大きいハッシュは、標準設定よりメモリや処理時間を使います。

既存の標準ハッシュはそのまま利用できます。ハッシュの自動再生成・保存やパスワード再設定は行いません。QL/Nyan8で以前読めた非正規の表記は拒否されるため、外部から取り込んだハッシュは上記形式を確認してください。生成・検証条件を変更するconfig.json項目を追加したものではありません。



NyanPUIには組み込みのOAuthユーザー管理APIはありません。ユーザーの作成・更新・管理が必要な場合は、利用者がJavaScriptなどで実装し、その処理へのアクセス制御も行ってください。認証方法やユーザーデータの保存形式は、アプリケーション側で定めてください。

旧設定から移行する場合は、`config.json` の `BasicAuth`、MCP定義の `oauth.adminUser`、その参照先の管理API定義を削除してください。`oauth.adminUser` が残ったAPI設定は読み込みエラーになります。管理認証用の `nyanOAuthAdminAuthorized` と、hookへの `operator_username`・`operator_password`・`admin_user_endpoint` の受け渡しも廃止しています。

OAuth discovery endpointは次のとおりです。

| endpoint | 用途 |
| --- | --- |
| `/.well-known/oauth-protected-resource/server_mcp_http` | MCPのProtected Resource Metadata |
| `/.well-known/oauth-authorization-server` | Authorization Server Metadata |
| `/oauth/register` | Dynamic Client Registration |
| `/oauth/authorize` | ログイン、同意、認可コード発行 |
| `/oauth/token` | PKCE検証とaccess token発行 |

### api.jsonの分割と多段include

`type: "include"` を使うとAPI定義を複数ファイルに分割できます。includeのキーがマウント名となり、子ファイルのAPIは `/` 区切りの完全名で公開されます。

```json
{
  "health": {"script": "./javascript/health.js"},
  "sub": {"type": "include", "path": "./sub/api.json"}
}
```

子の `sub/api.json` に `getItem` と、さらに `admin` includeがある場合、API名は `sub/getItem`、`sub/admin/...` となります。完全名はHTTP、WebSocket、JSON-RPC、`nyanCallMe`、push、public、schedule、ws_clientで共通です。

include定義に指定できるフィールドは`type`と`path`だけです。循環参照、展開後の重複名、重複JSONキー、マウント名の衝突や `/` を含む不正なマウント名は読み込みエラーになります。includeされない既存API名に `/` を含める書き方は引き続き利用できます。

通常 API は `GET`, `POST`, `PUT`, `DELETE` などのメソッドを受け付けます。`Content-Type: application/json` の JSON body、フォーム値、URL クエリを `nyanAllParams` にまとめて渡します。`api` が未指定の場合は、エンドポイントパスまたは `html` が入ります。

URLクエリと `application/x-www-form-urlencoded` のフォーム本文では、同じ項目を複数回指定すると、指定順の文字列配列で渡します。例えば `?id=1&id=2` は `["1","2"]`、1回だけの `?id=1` は文字列 `"1"` です。重複した値や空文字列も保持します。JSON本文の配列は、そのままの型で渡します。

一般の業務パラメータは、同名項目がURLと本文の両方にある場合、JSON・フォーム本文の値を優先します。本文の空文字列や `null` もURL側の値を置き換えます。両者を結合して配列にするものではありません。カンマ区切りの `?id=1,2` やJSON形式のURL値は文字列のままで、自動変換しません。制御用の `nyan_mode` は後述の専用ルールに従い、重複指定を拒否します。

`Content-Type: application/json` の本文が空、または空白だけの場合は、本文からの追加パラメータなしとして受理します。URL側の値は残り、必須項目などの判定は `paramCheck` で行えます。空でないJSON本文は全体を検証し、JSONオブジェクトまたは `null` の1文書として解析できない場合はHTTP 400で停止します。`{"x":1}{"x":2}` のような連結JSONや末尾の余分なデータを先頭部分だけで受理せず、`paramCheck`・本体・`outCheck`・Pushへ進みません。本文全体の `null` は追加パラメータなしとして扱い、`{"x":null}` は `x` を明示的な `null` にします。この規則は通常HTTPの共通収集処理についてのもので、OAuth・MCP・JSON-RPCの専用の入力規則を変更しません。

### public フォルダ公開（`type: "public"`）

`type: "public"` を指定すると、`path` のフォルダ配下にあるファイルをそのまま配信します。`path` は `api.json` が置かれているディレクトリからの相対パス、または絶対パスで指定できます。

```json
{
  "public": {
    "type": "public",
    "path": "./public",
    "description": "public フォルダ"
  }
}
```

この例では `./public/app.js` を `http://localhost:8009/public/app.js` で取得できます。リクエスト先が実在するファイルではない場合は 404 を返します。フォルダへのアクセスでは `index.html` を探さず、ディレクトリ一覧も表示しません。

### 実行前チェック（`paramCheck`）

`paramCheck` を指定すると、APIの本体実行前、または `type: "public"` のファイル配信前にJavaScriptを実行できます。通常HTTP・JSON-RPCに加え、MCP Tool、OAuth用API、`nyanCallMe()` の呼び出し先、Pushの配信先でも適用します。WebSocketでは接続前と、受信メッセージの `api` で指定されたAPIの処理前に適用します。

`type: "schedule"` と `type: "ws_client"` 自身のバックグラウンド実行では、`paramCheck` と `outCheck` を実行しません。ただし、それらのスクリプトから `nyanCallMe()` で通常APIを呼び出した場合は、呼び出し先のチェックを実行します。

```json
{
  "private-files": {
    "type": "public",
    "path": "./public/private",
    "paramCheck": "./javascript/check_login.js",
    "description": "認証付きファイル"
  }
}
```

通常 API にも同じように指定できます。

```json
{
  "private-api": {
    "script": "./javascript/private_api.js",
    "html": "./html/private.html",
    "paramCheck": "./javascript/check_login.js",
    "description": "認証付きAPI"
  }
}
```

`paramCheck` は次の JSON 形式を返します。JavaScriptの最後の評価値をチェック結果として使うため、オブジェクトを返す例では `({ ... });` と記述します。条件分岐で `return` を使う場合は、後述の例のように即時実行関数で囲んでください。

```js
({
  success: true,
  status: 200,
  result: {}
});
```

`paramCheck`・`outCheck` の `status` は必須で、200〜599の整数を指定してください。省略・`null`・文字列・小数（`200.5` など）・範囲外（1xxを含む）はチェック結果の形式エラーです。小数の切り捨てや既定値への補完は行いません。`success: false` の場合も同じ検証を行います。
通常HTTPでは形式エラーをHTTP 500として扱います。入力チェックの形式エラーでは本体・出力チェック・Pushを開始せず、出力チェックの形式エラーでは本体の結果を正常応答として送らず、Pushを停止します。本体の実行済み処理を取り消すものではありません。`nyanCallMe()` ではJavaScript例外、MCPではToolエラー、Push先では配信停止として扱います。
この形式検証はチェック結果に適用します。通常のAPI本体やOAuth hook本体の戻り値の形式は、それぞれの規則に従います。

`nyan_mode` は、省略または空文字列なら通常実行、正確な文字列 `"checkOnly"` なら入力チェックのみ実行します。`"CHECKONLY"`、`" checkOnly "`、`"normal"`、誤記、`null`・数値・真偽値・配列・オブジェクトは不正な指定として、入力チェック・本体を開始する前にエラーにします。入力チェック自体の副作用を取り消すドライランではありません。

`checkOnly` には `paramCheck`（対応する別名設定を含む）が必要です。未設定でも成功を返す旧動作は廃止しました。通常HTTP・public・WebSocket接続前では未設定をHTTP 404、不正なモードをHTTP 400で返します。JSON-RPCではどちらもHTTP 400・`error.code:-32602`、内部呼び出しではJavaScript例外、MCPではToolエラーです。OAuthの入力チェック未設定時はHTTP 500です。その他のチェック拒否・実行エラーの応答形式は従来どおりです。

一般の業務パラメータも本文を優先します。制御用の `nyan_mode` について、通常HTTP・public・OAuthでは、クエリと本文の両方にある場合は本文を優先します。クエリまたはフォーム内の重複指定は配列として保持して拒否します。本文の空文字列は通常実行への切り替え、本文の `null` はエラーです。既存の `CHECKONLY` や空白付き指定は `checkOnly` に、通常実行用の `normal` 等は省略または空文字列に変更してください。

チェックの通過・拒否は `success` で判定します。例えば `{success:true,status:403}` も通過します。`paramCheck` が通過した場合は本体へ進み、その `status` を本体のHTTPステータスとしては使用しません。`checkOnly` は本体を実行せず、チェック結果を返します。

`outCheck` は、本体の応答が想定されたデータになっているかを確認する出荷前検査です。`success:true` なら本体のステータス・本文・ヘッダーを保持し、チェックの `status`・`result` で変更しません。例えば、本体が201でチェックが200でも最終応答は201です。チェックが503でも `success:true` なら通過し、本体の成功・失敗やPush可否を変更しません。

```javascript
({success: true, status: 200, result: null});
```

チェックの `status` は通過時も200〜599の整数を必須とします。拒否は `success:false` で表し、本体の出力を止めて拒否内容を返します。通常HTTP・public・OAuthでは本体や配信処理のステータスを保持し、publicのRange・HEAD・条件付き要求にも通常どおり対応します。JSON-RPCの通常の本体結果は `outCheck` の有無によらずHTTP 200で返します。

MCP・内部呼び出し・WebSocket・Push先のチェックも `success` で通過を判定します。内部呼び出しの戻り値やWebSocketの本文を書き換えるものではありません。MCPのHTTP転送ステータスもチェックのステータスへ変更しません。OAuthの `verifyAccess` ではチェック通過後も、本体の認証判定が必要です。


JSON文字列で返す場合の `status` は `200` のように整数表記にしてください。NyanQLと同じく、JSON数値の `200.0` や `2e2` という表記も拒否します。JavaScriptオブジェクトの `status: 200.0` は実行時には数値の200となるため受理します。

`success: true`（`status` は200〜599の整数）の場合だけ次の処理へ進みます。それ以外は、通常のHTTP呼び出しでは `paramCheck` の結果を JSON として返し、HTTP ステータスも `status` の値になります。JSON-RPC呼び出し時は、後述のJSON-RPCエラー形式で返します。

```js
({
  success: false,
  status: 401,
  result: {
    message: "login required"
  }
});
```

`nyan_mode=checkOnly` を指定した場合は `paramCheck` だけを実行し、成功時も本処理へ進まずチェック結果を返します。`paramCheck` 未設定の場合はHTTP 404のエラーを返します。本体・出力チェック・Pushは実行しません。

`type: "public"` の `paramCheck` では、リクエストされた公開ファイルの情報を参照できます。

```js
var endpoint = nyanAllParams.nyan_public_endpoint; // 例: "public"
var path = nyanAllParams.nyan_public_path;         // 例: "docs/a.txt"
```

絶対パスは渡しません。認証・認可判定には公開フォルダ内の相対パスを使ってください。

### 出力前チェック（`outCheck`）

`outCheck` を指定すると、APIの本体実行後、または `type: "public"` のファイル送信前にJavaScriptを実行できます。MCP Tool、OAuth用API、`nyanCallMe()` の呼び出し先、Pushの配信先、WebSocket受信メッセージで指定されたAPIにも適用します。WebSocketの接続確立だけでは出力チェックは実行しません。

`outCheck` が成功した場合は本体の実行結果をそのまま出力します。通常HTTPで失敗した場合は `outCheck` の結果をJSONとして出力し、JSON-RPCでは後述のJSON-RPCエラー形式で返します。MCP ToolではToolエラー、`nyanCallMe()` ではJavaScriptの例外となり、Pushでは配信を止めます。本体の実行自体が失敗して結果を取得できなかった場合は、`outCheck` を実行しません。

```json
{
  "checked-api": {
    "script": "./javascript/main.js",
    "outCheck": "./javascript/out_check.js",
    "description": "出力前チェック付きAPI"
  }
}
```

`type: "public"` にも指定できます。この場合、ファイル送信前にファイル内容を `outCheck` へ渡して検査します。

```json
{
  "public": {
    "type": "public",
    "path": "./public",
    "paramCheck": "./javascript/check_login.js",
    "outCheck": "./javascript/out_check.js",
    "description": "チェック付き public フォルダ"
  }
}
```

`outCheck` は `paramCheck` と同じ JSON 形式を返します。

```js
({
  success: true,
  status: 200,
  result: {}
});
```

`success: true`（`status` は200〜599の整数）の場合に本体のステータス・本文・ヘッダーを維持して出力します。それ以外は、通常のHTTP呼び出しでは `outCheck` の結果を JSON として返し、HTTP ステータスも `status` の値になります。

本体の実行結果は `nyanAllParams.nyan_output` で参照できます。

```js
(function () {
  if (nyanAllParams.nyan_output.body.indexOf("expected") >= 0) {
    return {
      success: true,
      status: 200,
      result: {}
    };
  }

  return {
    success: false,
    status: 409,
    result: {
      message: "output mismatch"
    }
  };
})();
```

`nyan_output` には `status`, `contentType`, `headers`, `body`, `bodyBase64`, `bodyLength` が入ります。互換用に `nyan_output_status`, `nyan_output_content_type`, `nyan_output_body`, `nyan_output_body_base64` も利用できます。`nyan_output.body` と `nyan_output_body` はどちらも文字列です。JSONの本文をオブジェクトや配列として扱う場合は、`JSON.parse(nyanAllParams.nyan_output.body)` などで解析してください。

`type: "public"` の `outCheck` でも、リクエストされた公開ファイル名を参照できます。

```js
(function () {
  var path = nyanAllParams.nyan_public_path;

  if (path === "test.txt" && nyanAllParams.nyan_output.body === "expected") {
    return {
      success: true,
      status: 200,
      result: {}
    };
  }

  return {
    success: false,
    status: 409,
    result: {
      message: "file output mismatch",
      path: path
    }
  };
})();
```

### `/nyan`と入出力スキーマ

`GET /nyan`または`GET /nyan/`は通常APIだけを一覧表示します。`public`、`schedule`、`ws_client`は含まれません。`GET /nyan/{API名}`では通常APIの詳細と`inputSchema`、`outputSchema`、`schemaSource`を返します。includeされたAPIも`/nyan/sub/admin/getItem`のような完全名で取得できます。

入力スキーマは`paramCheck`のトップレベルに`nyanInputSchema`、出力スキーマは`outCheck`に`nyanOutputSchema`として宣言します。

```js
const nyanInputSchema = {
  type: "object",
  properties: {id: {type: "integer"}},
  required: ["id"],
  additionalProperties: false
};
```

```js
const nyanOutputSchema = {
  type: "object",
  properties: {status: {const: 200}},
  required: ["status"]
};
```

入力は`nyanInputSchema`、本体scriptの旧形式`nyanAcceptedParams`、空スキーマの順で解決します。出力は`nyanOutputSchema`、空スキーマの順です。legacy入力を利用した場合は互換性のため`nyanAcceptedParams`も返します。`nyanOutputColumns`は公開しません。

スキーマはJavaScriptを実行せずASTから静的に読み取ります。オブジェクト、配列、文字列、数値、真偽値、`null`を利用できます。関数呼び出し、spread、識別子参照などの動的な定義はスキーマ解決エラーになります。スキーマファイルは詳細リクエストごとに読み直されます。

MCPの `tools/list` と `tools/call` は設定スナップショットの作成時に解決したスキーマを使います。スキーマファイルだけを変更してもMCPには反映されません。HTTPモードではapi.jsonの内容変更を伴う正常なリロード、または再起動が必要です。stdioモードは再起動してください。JS本体やチェックの実行時読込とは別の更新条件です。MCP参照先のスキーマが不正なら設定の読込・リロードに失敗します。

通常APIへのHTTP・JSON-RPC呼び出しでは、ここで公開するJSON Schemaによるリクエスト・レスポンスの自動検証は行いません。実際の検証は従来どおり `paramCheck` と `outCheck` が担当します。一方、MCP Toolでは入力JSON Schemaによる自動検証を行い、出力スキーマがあり応答の `status` が400未満の場合は出力JSON Schemaでも検証します。MCPの `checkOnly` では入力検証と `paramCheck` だけを実行し、出力検証は行いません。

### WebSocket レシーバー（`type: "ws_client"`）

`type: "ws_client"` を指定すると NyanPUI 自身が WebSocket クライアントになり、起動時に常時接続します（HTTP エンドポイントとしては登録されません）。

```json
{
  "receiver_main": {
    "type": "ws_client",
    "connectURL": "ws://127.0.0.1:8000/ws",
    "script": "./javascript/ws/receiver_main.js",
    "description": "WebSocket 受信処理"
  }
}
```

`connectURL` は `env:WS_URL` のように環境変数からも指定できます。
`script` の相対パスは `api.json` が置かれているディレクトリから解決されます。`connectURL` はファイルパスではないため、相対パス解決の対象ではありません。

受信したメッセージは `script` に渡され、次の値を `nyanAllParams` で参照できます。`script` の戻り値が空でない場合は、接続先 WebSocket にテキストメッセージとして返信します。

起動時はすぐに接続を試みます。再接続の待ち時間は1秒から始まり、接続失敗が続くと2秒、4秒、8秒、16秒、最大30秒へ増えます。接続に成功した後の切断では、過去の失敗回数にかかわらず1秒から再接続を試みます。

| キー | 内容 |
| --- | --- |
| `ws_client` | ws_client 名 |
| `ws_message_type` | `text` または `binary` |
| `ws_message_text` | 受信内容の文字列 |
| `ws_message_base64` | バイナリ受信時の Base64 文字列 |
| `ws_message_json` | テキスト受信内容が JSON として読めた場合の値 |
| `ws_connect_url` | 接続先 URL |
| `ws_description` | `api.json` の説明文 |

`ping`・`pong`・`close` の制御フレームはWebSocketライブラリが処理し、レシーバーの `script` には渡しません。

#### 動作確認（NyanPUI 自身に接続）

リポジトリ同梱の `api.json` には、NyanPUI 自身の `/push/receive` に接続するサンプル（`ws_client/self_push_receive`）があります。

1. `log.Level` を `debug` にして `./NyanPUI` を起動（`ws_client_starting` イベントの `client` が `ws_client/self_push_receive`、`origin` が `ws://127.0.0.1:8009` になります）
2. ブラウザで `http://localhost:8009/push/request` を開く（push が飛びます）
3. 設定したログ出力先に `ws_client_message_received` イベントが出ればOK

ポートを変更している場合は `api.json` の `connectURL` を合わせてください。

### 定期実行ジョブ（`type: "schedule"`）

`type: "schedule"` を指定すると、NyanPUI の起動時に定期実行ジョブとして登録されます。HTTP エンドポイント、`/nyan` の API 一覧、JSON-RPC には公開されません。

```json
{
  "schedule_debug_every_minute": {
    "type": "schedule",
    "script": "./javascript/schedule_debug.js",
    "trigger": {
      "type": "cron",
      "value": "* * * * *"
    },
    "description": "schedule の動作確認用。1分ごとにログへ実行時刻を出力します。"
  }
}
```

現在サポートしている `trigger.type` は `cron` です。`trigger.value` は `分 時 日 月 曜日` の 5 フィールドで指定します。
`script` の相対パスは `api.json` が置かれているディレクトリから解決されます。

例:

```text
* * * * *          # 毎分
*/15 9-10 * * 1-5 # 平日 9:00-10:59 の15分ごと
0 10 * * *         # 毎日 10:00
```

schedule の `script` では通常 API と同じ Goja 環境を使えます。加えて `nyanAllParams` に次の値が入ります。

| キー | 内容 |
| --- | --- |
| `nyan_job_name` | ジョブ名 |
| `nyan_schedule_trigger_type` | トリガー種別。現在は `cron` |
| `nyan_schedule_trigger` | cron 式 |
| `nyan_schedule_time` | 実行予定時刻 |
| `nyan_schedule_description` | `api.json` の説明文 |

同梱の `api.json` には動作確認用の `schedule_debug_every_minute` を追加しています。起動すると1分ごとに `javascript/schedule_debug.js` が実行され、`info` では `schedule_completed` イベントを記録します。`console.log` による実行時刻の詳細は `debug` 時だけ `script_console` イベントとして出力されます。

## アプリケーションの実行

* `config.json` と `api.json` を編集後、実行ファイルを起動。設定ファイルを別の場所に置く場合は `--api` / `--config`、または `NYAN_API_PATH` / `NYAN_CONFIG_PATH` で指定します。
* デフォルトで [http://localhost:8009/](http://localhost:8009/) にアクセスするとサンプルが表示されます。 Windows MacOS Linuxで実行可能です。 各自でビルドいただくか、[リリース](https://github.com/NyanQL/NyanPUI/releases)からダウンロードしてください。
* `/nyan` にアクセスすると通常APIの一覧を、`/nyan/{API名}`では入出力スキーマを含む詳細をJSONで取得できます。
* `/css`, `/images`, `/js`, `/favicon.ico` は `html/` 配下の静的ファイルとして配信されます。

<a id="deployment"></a>
### 運用上の前提とファイル権限

NyanPUIは、信頼できる管理者が用意したAPI定義とJavaScriptを実行する前提です。スクリプトはNyanPUIの実行ユーザーのOS権限で、`nyanHostExec` によるコマンド実行や、ファイルの読み書き・削除を行えます。

`config.json`、include先を含むAPI定義、スクリプト、共通JavaScriptライブラリ、およびそれらを配置するディレクトリの書き込み権限は、信頼できる管理者に限定してください。これらを書き換える権限は、NyanPUIに実行させる処理を変更できる権限になります。

ファイル操作の相対パス基準は、最上位のAPI定義ファイルがあるディレクトリです。この基準はアクセス範囲を制限するものではなく、絶対パスや `../` も使用できます。実際に操作できる範囲は、OSのアクセス権や実行環境によって決まります。

実行中のAPI定義の変更は、ホットリロードが有効な場合に自動反映されます。JavaScript本体は実行のたびに読み込むため、`APIHotReload.Enabled` を `false` にしても変更は次回の実行に反映されます。共通ライブラリも既定では毎回読み込みますが、`javascript_include_cache` が `true` の場合は再起動まで起動時の内容を使います。

通常HTTPは全インターフェースで待ち受けます。localhostのURL例は公開範囲を制限する設定ではありません。OSのファイアウォール等で到達元を制限し、必要なAPIだけを定義してください。通常API・JSON-RPC・public・WebSocketに必要な認証・認可はparamCheck等で実装します。MCPのOAuthを設定しても、Tool参照先の通常APIへの直接呼出しが自動で保護されるわけではありません。組込の `/css`・`/images`・`/js` 等へ秘密情報を置かず、認証が必要なファイルはparamCheckを持つpublic定義等で扱います。CORSやOrigin制限は利用者認証の代わりにはなりません。

外部公開ではcertPath/keyPathに証明書と秘密鍵を指定してHTTPSを使用します。MCP/OAuthのURLは実際のリクエストのschemeとHostから生成し、X-Forwarded-Proto等では自動補正しません。proxyからPUIへもTLSで接続して公開Hostを保持するなど、issuer/resourceが公開URLと一致する構成を確認してください。OAuth状態ファイルと秘密鍵は、配信フォルダや配布物から分離してください。

## ビルド

ビルドには [go.mod](go.mod) に記載されたGoバージョン（現時点では1.27.4）を使用し、リポジトリのルートで実行してください。macOSで外部リンカを使う場合はXcode Command Line Toolsも必要です。

### macOS

`dyld: missing LC_UUID load command` で起動時に abort する場合は、外部リンカでビルドしてください。

`go build -ldflags="-linkmode=external" -o NyanPUI main.go`

ビルドしたバイナリのバージョンをログに出したい場合は、`-X main.buildVersion=...` を指定します。

`go build -ldflags="-linkmode=external -X main.buildVersion=v1.2.3" -o NyanPUI main.go`

### Windows / Linux

Linuxは `go build -o NyanPUI main.go`、Windowsは `go build -o NyanPUI.exe main.go` です。

## JavaScript 実行 (Goja) 環境で使用できる変数と関数

* リクエストパラメータ: `nyanAllParams`
* テンプレート HTML: `nyanHtmlCode`
* コンソール出力: `console.log()`
* リクエストヘッダーの取得: `nyanGetRequestHeaders()`
* Cookie 操作: `nyanGetCookie()` / `nyanSetCookie()`
* プロセス内の共有ストレージ操作: `nyanGetItem()` / `nyanSetItem()` / `nyanRemoveItem()`
* 外部 APIの呼び出し : `nyanGetAPI()` / `nyanJsonAPI()` / `nyanCallAPI()`
* ホスト側でコマンドを実行し、結果を取得する: `nyanHostExec()`
* ファイル読み込み: `nyanGetFile()`
* 共通ファイル保存: `nyanWriteTextFile(path, text)` / `nyanWriteBase64File(path, base64)`
* ファイルのatomic保存・削除: `nyanSaveFile()` / `nyanDeleteFile()`
* バイナリをBase64で取得: `nyanReadFileB64()`
* OAuth等で使う乱数・hash・Base64: `nyanRandomBase64URL()` / `nyanSHA256Base64URL()` / `nyanBase64Decode()`
* 指定したAPIを内部実行: `nyanCallMe({ api: "sample/json" })`

それぞれの使い方は次のとおりです。
### 1. **nyanAllParams**
GET/POST/JSON 受信パラメータをまとめたオブジェクトです。
console.log で内容を確認できます。
```javascript 
console.log(nyanAllParams);
```

### 2. **nyanHtmlCode**
nyanHtmlCode には `api.json` で指定した HTML ファイルの内容が文字列として格納されています。
HTMLコードを加工して出力する場合にはこちらの変数を利用してください。

### 3. **console.log()**
console.log は `log.Level` が `debug` のときだけ、JSONログの `script_console` イベントとして内容を出力します。
出力先は config.json の `log.EnableLogging` で制御し、`true` ならログファイル、`false` なら標準エラーへ出力します。
```javascript
console.log("Hello, NyanPUI!");
```

### 4. **nyanGetCookie / nyanSetCookie**
cookie の取得と設定ができます。
```javascript
// Cookie の取得
var cookieValue = nyanGetCookie("cookieName");
console.log("Cookie Value: " + cookieValue);
// Cookie の設定
nyanSetCookie("cookieName", "cookieValue");
```
### 5. **nyanGetItem / nyanSetItem / nyanRemoveItem**

NyanPUIプロセス内のメモリにキーと値を保存します。同じプロセスの各API・JavaScript実行で共有され、API設定の再読込でも保持されます。プロセスを再起動すると消えます。

`nyanSetItem(key, value)` はキーと値を文字列に変換して保存し、同じキーがあれば上書きします。`nyanGetItem(key)` は保存した文字列を返し、キーが存在しなければ `null` を返します。`nyanRemoveItem(key)` は文字列に変換したキーのデータを削除します。存在しないキーの削除や、引数なしの呼び出しでは何もしません。`nyanSetItem` と `nyanRemoveItem` の戻り値は `null` です。

```javascript
// 値を保存
nyanSetItem("itemKey", "itemValue");
// 値を取得
var itemValue = nyanGetItem("itemKey");
console.log("Item Value: " + itemValue);
// 不要になったデータを削除
nyanRemoveItem("itemKey");
console.log(nyanGetItem("itemKey")); // null
```

自動削除や有効期限、件数・サイズの上限はありません。動的にキーを増やす場合は、不要になった時点でJavaScript側から削除してください。空文字を保存してもキー自体は削除されません。

### 6. **nyanGetAPI / nyanJsonAPI / nyanCallAPI**
外部 API を呼び出します。

* `nyanGetAPI(url, username, password)` は GET リクエストを送信します。
* `nyanJsonAPI(url, jsonData, username, password, headers)` は JSON を POST します。
* `nyanCallAPI(url, jsonData, username, password, headers)` は `nyanJsonAPI()` のラッパーで、引数と挙動は同じです。

`jsonData` には JSON 文字列を渡してください。JavaScript オブジェクトを送る場合は `JSON.stringify()` してください。
`headers` は省略可能で、オブジェクトまたは JSON 文字列で指定できます。

`nyanGetAPI` のURL引数は必須です。引数なしの `nyanGetAPI()` は、送信前に `TypeError: nyanGetAPI requires a URL` を投げます。
認証引数は省略可能で、省略した値は空文字列として扱います。URLだけなら認証なし、ユーザー名だけなら空パスワードでBasic認証を付けて送信します。ユーザー名が空文字列ならBasic認証は付けません。
明示的な `undefined`・`null` は省略とは異なり、従来どおり文字列 `"undefined"`・`"null"` に変換します。

GETのパラメータはURLのクエリ文字列に含めます。値に日本語・空白・`&` などが含まれる場合は `encodeURIComponent()` でエンコードしてください。戻り値は応答本文の文字列です。

```javascript
const name = "猫 & neko";
const url = "https://example.com/api?name=" + encodeURIComponent(name) + "&limit=10";
const response = nyanGetAPI(url); // 認証なし
// Basic認証が必要なら nyanGetAPI(url, "alice", "password")
```

以前は引数が3個未満の場合に通信せず空文字列を返していましたが、現在はURLを指定すれば認証引数を省略してもGETを実行します。

HTTP 404・500でも本文を取得できればその本文の文字列を返します。URL不正・通信失敗・本文の読取失敗では、PUIはログを記録して空文字列を返します。正常な空本文との区別は戻り値だけではできません。QL/Nyan8の同関数が通信失敗を例外にする挙動とは異なります。

```javascript
// GET リクエスト
var response = nyanGetAPI("https://api.example.com/data", "nyan", "password");
console.log("GET Response: " + response);

// JSONをPOSTして リクエスト
var postData = JSON.stringify({ key: "value" });
var jsonResponse = nyanJsonAPI("https://api.example.com/update", postData, "nyan", "password");
var jsonResponse2 = nyanCallAPI("https://api.example.com/update", postData, "nyan", "password");
console.log("POST Response: " + jsonResponse);
```

header を追加したい場合は第5引数に指定してください。
```javascript
const headers = {
  "Content-Type": "application/json",
  "X-Custom-Header": "CustomValue"
};
var response = nyanCallAPI("https://api.example.com/data", postData, "nyan", "password", headers);
```

### 7. **nyanHostExec**
ホスト側でコマンドを実行し、結果を取得します。
```javascript
var result = nyanHostExec("ls -la");
console.log("Command Result: " + result.stdout);
```
戻り値はNyanQL・Nyan8と同じJavaScriptオブジェクトです。`JSON.parse()` は不要です。上記例では `stdout` に ls コマンドの結果が格納されます。
```json
{
  "success": true,
  "exit_code": 0,
  "stdout": "コマンドの標準出力",
  "stderr": "コマンドの標準エラー出力"
}
```

コマンドの非0終了も同じ形式で返し、`success` は `false`、`exit_code` は終了コードになります。シェル自体を起動できない場合はJavaScriptの例外となり、`try` / `catch` で処理できます。引数なしの場合は、3製品共通の `TypeError: nyanHostExec: command required` を投げます。明示的な `undefined`・`null` 等の文字列変換は従来どおりで、引数省略とは区別します。

**旧版からの移行**：`JSON.parse(nyanHostExec(command))` は `nyanHostExec(command)` に変更してください。結果の文字列が必要な場合は `JSON.stringify(nyanHostExec(command))` を使います。引数なしを失敗結果で判定していたコードは `try` / `catch` で処理してください。

API本体の最終評価値にこのオブジェクトを直接置くと、通常HTTPでは既存のHTTP応答指定として解釈され、`body` がないため空本文になります。コマンド結果をJSON本文にする場合は、次のように指定します。PUIのHTTP応答形式は変更していません。

```javascript
const execution = nyanHostExec("echo hello");
({status: 200, contentType: "application/json", body: execution});
```

### 8. **nyanGetFile**
ファイルを読み込み、内容を文字列として取得します。
ファイルのパスは最上位の API 定義ファイルがあるディレクトリからの相対パス、または絶対パスで指定できます。
指定したファイルが存在しない場合はnullが返ります。
```javascript
var fileContent = nyanGetFile("./path/to/file.txt");
console.log("File Content: " + fileContent);
```

### 9. **nyanSaveFile / nyanDeleteFile**

テキストファイルを保存・削除します。相対パスは最上位の API 定義ファイルがあるディレクトリを基準にします。絶対パスも指定できます。

```javascript
nyanSaveFile("./state/example.json", JSON.stringify({ok: true}));
nyanDeleteFile("./state/example.json");
```

`nyanSaveFile` は親ディレクトリをmode 0750で作成し、同じディレクトリの一時ファイルへmode 0600で書き込んだ後、atomic renameします。`nyanDeleteFile` は対象が存在しない場合も成功扱いです。その他のI/OエラーはJavaScript例外になります。


### 共通ファイル保存：nyanWriteTextFile / nyanWriteBase64File

NyanQL・Nyan8・NyanPUIで同じ引数順・戻り値を使えます。第1引数が保存先、第2引数が保存する内容です。

```javascript
nyanWriteTextFile("./files/hello.txt", "こんにちは");
nyanWriteTextFile("./files/result.json", JSON.stringify({ok: true}));
nyanWriteBase64File("./files/hello.bin", "aGVsbG8="); // hello のバイト列を保存
```

- `nyanWriteTextFile(path, text)`：文字列をUTF-8で保存します。
- `nyanWriteBase64File(path, base64)`：標準Base64をデコードして保存します。Base64URLやData URLは受け付けません。必要な `=` は省略できません。CR/LFの改行は許容します。
- 成功時は `true`、失敗時はJavaScript例外です。引数不足・文字列以外・空または空白だけのパス・不正なBase64は `TypeError`、保存時のI/Oエラーは `GoError` です。オブジェクト等の暗黙の文字列化は行いません。余分な引数は無視します。
- 第2引数の空文字列は有効で、空ファイルを保存します。既存ファイルは上書きします。
- 相対パスは実行開始時の最上位API定義ファイルのフォルダが基準です。include先でも同じで、設定の再読込後も実行中の基準を保持します。絶対パスはそのまま使えます。最上位設定の絶対パスを取得できない実行環境では、相対パスを例外として拒否します。
- 親フォルダがなければmode `0750` で作成します（umaskの影響を受けます）。同じフォルダの一時ファイルへmode `0600` で書き込み、同期・close成功後にrenameで置き換えます。上書き後のファイルもmode `0600` になります。保存先がシンボリックリンクならリンク自体を置き換えます。

既存の `nyanSaveFile(path, text)` は引数順・保存形式・戻り値を変更せず残しています。既存コードの書き換えは不要です。

### 10. **nyanRandomBase64URL / nyanSHA256Base64URL / nyanBase64Decode**

OAuth、PKCE、key-valueファイル名などに必要な値を生成・変換します。

```javascript
var token = nyanRandomBase64URL(32);
var digest = nyanSHA256Base64URL("value-to-hash");
var plain = nyanBase64Decode("dXNlcjpwYXNzd29yZA==");
```

`nyanRandomBase64URL` の引数は乱数のbyte数で、1から1024まで指定できます。省略時は32です。戻り値とSHA-256 digestはpaddingなしBase64URLです。`nyanBase64Decode` は標準Base64文字列をdecodeします。

### 11. **nyanReadFileB64**
バイナリファイルをBase64文字列として取得します。
ファイルのパスは最上位の API 定義ファイルがあるディレクトリからの相対パス、または絶対パスで指定できます。存在しない場合は JavaScript 例外になります。
```javascript
var b64 = nyanReadFileB64("./files/example.bin"); // 利用者が用意したファイル
console.log(b64);
```

### 12. **nyanCallMe(data)**
同一 NyanPUI プロセス内で、自身の API を直接実行します。  
`nyanGetAPI` / `nyanJsonAPI` と異なり HTTP/HTTPS を経由しないため、証明書設定や `port` に依存しません。

```javascript
const result = nyanCallMe({ api: "sample/json" });
console.log(result);
```

#### 挙動

* 呼び出し先には `script` が必要です。HTMLだけのAPIは内部呼出しの対象外で、`checkOnly` でもparamCheckの前に拒否します。通常HTTPではHTMLだけのAPIにもparamCheck/checkOnlyを適用できます。
* `data.api` は必須です。呼び出し先 API 名を空でない文字列で指定してください。省略・空文字・空白だけの文字列・文字列以外の値は `nyanCallMe: api is required` の例外になります。HTTPリクエストのURLやクエリからの自動補完は行いません。
* 引数オブジェクトは呼び出し先 API の `nyanAllParams` に渡されます（`api` は呼び出し先名で上書き）。
* 呼び出し先に設定した `paramCheck` → 本体スクリプト → `outCheck` の順で実行します。チェック拒否・不正なチェック結果・例外は、呼び出し元のJavaScriptで `try` / `catch` できる例外になります。実行前の拒否時は本体を実行せず、出力前の拒否時は本体の結果を返しません。
* `outCheck` の `nyan_output` は、戻り値が `{status, headers, contentType, body}` 形式の場合は通常HTTPと同様に生成します。それ以外の戻り値は、文字列をそのまま、オブジェクト・配列・数値・真偽値・`null` をJSON本文として渡します。チェックに成功した場合の戻り値は変わりません。
* `nyan_mode: "checkOnly"` を渡した場合は `paramCheck` の結果オブジェクトを返し、本体と `outCheck` を実行しません。`paramCheck` 未設定時、不正なモード指定時、チェックが拒否された場合はJavaScript例外になります。
* 呼び出し先の戻り値が JSON 文字列の場合は自動でオブジェクト化されます。
* Push判定では、配列や通常のオブジェクトをJavaScriptの暗黙の文字列化に通しません。`[{"toString":"label","value":1}]` のような配列も元の値を保持します。配列要素がJSON文字列でも、その内容を本体最上位の業務エラーとして扱いません。構造化HTTP応答のstatus/bodyの判定と、チェック拒否時の例外は従来どおりです。
* `type: "ws_client"` のエンドポイントは `nyanCallMe` では呼び出せません。
* `type: "schedule"` のエンドポイントは `nyanCallMe` では呼び出せません。
* 失敗時は JavaScript 側で例外になります。

### 13. **nyanPlate(data, htmlCode)**

テンプレート内に `data-nyan*` 属性を記述し、`nyanPlate(data, htmlCode)` で動的置換します。この関数は組込ではなく、config.jsonの `javascript_include` に `./javascript/lib/nyanPlate.js` を指定して読み込みます（nyanPlateToJson.jsだけでは定義されません）。

自動HTMLエスケープは行いません。`data-nyanString` と `data-nyanHtml` はいずれも値をHTMLへ直接埋め込み、属性値も直接置換します。外部入力を使う場合は、本文・属性・URL等の用途に応じたエスケープや検証をアプリケーション側で行ってください。
詳細については [nyanPlate.js](javascript%2Flib%2FnyanPlate.js) の文頭にコメントで記載していますので
そちらを参照してください。

### 14. **nyanGetRequestHeaders()**

Nyan8と同じ形式で、現在のHTTPリクエストのヘッダーをオブジェクトとして取得します。通常API、JSON-RPC、`paramCheck` / `outCheck` など、HTTPリクエストに伴うJavaScriptから使用できます。`nyanCallMe()` の呼び出し先にも元のリクエスト情報を引き継ぎます。

```javascript
const headers = nyanGetRequestHeaders();
const origin = headers["Origin"] || "";
const userAgent = headers["User-Agent"] || "";
```

ヘッダー名は `Origin`、`User-Agent` などの表記に正規化されます。値は文字列で、同名ヘッダーの複数の値はカンマで連結します。取得するのは実際の受信ヘッダーで、クエリーやJSONのパラメーターからは補いません。返されたオブジェクトを書き換えても元のヘッダーは変わりません。`Host` は含みません。

`schedule`、`ws_client`、MCPのstdioなど、HTTPリクエストを伴わない実行では空のオブジェクト `{}` を返します。WebSocket接続時と接続後のチェック処理では、接続時のHTTPリクエストヘッダーを取得します。

## WebSocket サンプル

Push先の `paramCheck`・本体・`outCheck` では、`nyanAllParams.api` は **現在実行しているPush先APIの名前** です。NyanQL・Nyan8・NyanPUIで共通です。例えば `saveItem` の `push` が `itemsChanged` なら、Push先では `itemsChanged` になります。複数の起動元が同じPush先を使う場合も同じ名前です。`group/itemsChanged` のような完全なAPI名を保持します。

Push用にコピーしたパラメータの `api` を設定するため、起動元の `api` や応答は変更しません。起動元のAPI名を記録したい場合は、起動元の処理でPush実行前に記録してください。起動元名を自動設定する `sourceApi` 等の項目は追加していません。既存のNyan8/PUIでPush内の `api` を起動元の識別に使っていたコードは、この仕様に合わせて調整してください。Push先の選択・配信チャンネルは引き続き `push` 設定で決まります。


WebSocket による双方向通信とプッシュ通知のサンプルを同梱しています。

* フロント: `http://localhost:8009/push/test`
* プッシュ: `http://localhost:8009/push/request` → `ws://localhost:8009/push/receive`

サーバー側のWebSocket受信では、JSONオブジェクトの各値は文字列である必要があります。`nyan_mode:null` を含む `null`・数値・真偽値・配列・オブジェクトの値は、text/binaryのどちらでも `Invalid JSON` を返し、入力チェック・HTML配信・出力チェックへ進みません。接続は維持します。モード省略・空文字列は通常のHTML返却、`"checkOnly"` は入力チェックのみ、不正な文字列モードはstatus 400のチェックエラーです。API本体scriptやPushを直接起動するものではありません。

通常HTTP・JSON-RPC・`nyanCallMe()` の呼び出し先・MCP Tool（HTTP・stdio）の参照先APIに `push` を設定すると、チェックと結果の検証を通過した場合に、指定先の内容をWebSocket接続へ配信します。通常HTTPでは応答を書き込んだ後、内部呼び出しとMCPでは結果を返す前にPushを実行します。元の応答内容・戻り値の型・MCPの `isError` 判定は維持します。

Push元は、本体の応答ステータスが200〜399で、JSON結果の最上位に真偽値の `success:false` がないことを条件とします。JSON文字列も解析して判定し、数値の `status` がある場合は200〜399の整数が必要です。構造化HTTP応答では外側のステータス・成功フラグと、`body` のJSON最上位も確認します。任意の入れ子を再帰的に調べるものではありません。フラグの省略、文字列の `"false"`、通常のHTML・テキスト・空の応答は、それだけでは業務エラーとしません。本文やヘッダーを書き換えるものではありません。

MCPではJSON形式・出力スキーマ・サイズの検証後にPushを起動します。リクエストID・エスケープ・結果の重複フィールドを含む応答全体が4 MiBを超える場合も、Push前にToolエラーにします。

HTTP 4xx・5xxの応答、チェック拒否、スクリプト例外、HTML読み込みや応答変換の失敗、`nyan_mode=checkOnly` の場合はPushを実行しません。本体スクリプトが明示的に `status: 500` などを返した場合も対象です。

購読者がいなくてもPush先スクリプトは実行します。stdioから別プロセスのHTTPサーバーへ通知を中継する機能ではありません。親APIと `nyanCallMe()` の子APIにそれぞれ `push` があれば独立して実行し、自動でまとめません。子の完了時に実行したPushは、その後に親が失敗しても取り消しません。

Pushの配信先APIにもチェックを適用し、`paramCheck` → 配信内容の生成 → `outCheck` → WebSocket配信の順で処理します。配信先のチェック拒否・不正なチェック結果・例外、または `checkOnly` の場合は配信しません。配信先の拒否・実行エラー・結果の文字列変換時の例外によって、配信元の成功応答を変更することはありません。Push先が通知内容として `success:false` や `status:503` を返すこと自体では配信を止めず、Push先のチェックに従います。

配信先の本体とチェックには、配信元の `nyanAllParams` を複製して引き継ぎ、`api` をPush先API名に置き換えます。たとえば `push: "group/itemsChanged"` なら、配信先の `paramCheck`・本体・`outCheck` での `nyanAllParams.api` は `group/itemsChanged` です。配信元のパラメータは変更しません。`outCheck` の `nyan_output.body` は実際に配信する文字列で、`status` は200、`contentType` は `text/html; charset=utf-8` です。

Push先の本体・前後チェック・内部の `nyanCallMe` では、配信元のCookieとリクエストヘッダーを参照できます。この実行経路の `nyanSetCookie` は何も変更せず、配信元のHTTP応答へ影響しません。

同じ配信先APIを購読する全接続へ配信します。切断・送信失敗した接続だけを閉じて登録から除去し、他の接続への配信を続けます。最後の接続が終了すると、そのAPIの接続登録も削除します。

### JavaScriptによる接続前のOriginチェック

WebSocketの接続先APIに `paramCheck` を設定すると、接続確立前にチェックを実行します。次のスクリプトでは、指定したOriginのみ許可し、Originがない場合も拒否します。許可する値と、Originがない場合の扱いはJavaScript側で決めてください。

```javascript
// api.jsonの接続先APIで、このファイルをparamCheckに指定します。
const origin = nyanGetRequestHeaders()["Origin"] || "";
const allowed = origin === "https://app.example.com";
({
  success: allowed,
  status: allowed ? 200 : 403,
  result: allowed ? null : { message: "Origin not allowed" }
});
```

拒否するとHTTP 403を返し、WebSocket接続は確立しません。このチェックは同じAPIへの通常HTTPリクエストにも適用されます。チェックを設定しなければ、NyanPUIはWebSocket接続に対するOrigin制限を自動では行いません。

## JSON-RPC 対応
JSON-RPC 2.0 API を実装しています。（Batch は未実装）。
/nyan-rpc エンドポイントに POST リクエストを送ると、JSON-RPC 形式でレスポンスが返ります。
```json
{
  "jsonrpc": "2.0",
  "method": "api名",
  "params": {
    "foo": "bar"
  },
  "id": 1
}
```

`method` には `api.json` の API 名を指定します。JSON-RPCから呼べるのは `type: "api"` またはtypeを省略した通常APIで、`script` が必須です。`ws_client`、`public`、`schedule`、`mcp` など、それ以外の種別は呼び出せません。

また、いずれかのMCP定義の `oauth` から参照されるAPIは、通常APIとして定義されていてもJSON-RPCからは呼び出せません。対象は `authorizationServerMetadata`、`protectedResourceMetadata`、`authorize`、`token`、`register`、`verifyAccess` の全役割です。対象外のAPIにはHTTP 200でJSON-RPCエラー `-32601`（`Method not found`）を返し、チェック・本体・Pushを実行しません。この制限はホットリロード後の定義にも適用されます。

成功時の `result` は JavaScript の戻り値の型を保ちます。オブジェクト、配列、数値、真偽値は対応するJSONの値になり、`null` または `undefined` は `null` になります。文字列はそのまま文字列として返します。`JSON.stringify(...)` の結果など、JSON形式の文字列を自動で解析することはありません。

配列の戻り値は、`outCheck` の `nyan_output_body` にJSON配列を表す文字列として渡します。JavaScriptの配列として扱う場合は `JSON.parse(nyanAllParams.nyan_output_body)` で解析してください。このとき `nyan_output_status` は200、`nyan_output_content_type` は `application/json` です。配列要素の `toString` による文字列変換は行わず、要素内の `success:false` や `status:500`、それらを含む文字列だけを理由にPushを抑止しません。出力チェックが拒否した場合は、従来どおりPushを実行しません。

例えば、スクリプトが次のオブジェクトを返す場合です。

```javascript
({ ok: true, count: 3, items: [1, 2, 3] });
```

JSON-RPCの応答は次のようになります。

```json
{"jsonrpc":"2.0","result":{"ok":true,"count":3,"items":[1,2,3]},"id":1}
```

通常HTTP向けの `{status, headers, contentType, body}` 形式を返した場合も、オブジェクト全体が `result` になります。`body` だけを取り出したり、そのヘッダーをJSON-RPCのHTTP応答に設定したりはしません。戻り値をJSONに変換できない場合は、HTTP 200でJSON-RPCエラー `-32603`（`Invalid script response`）を返し、Pushを実行しません。

JSON-RPCからのPushは前後チェック通過後、本体結果の `status` が200〜399で、トップレベルの `success` が真偽値の `false` ではない場合に実行します。`status` 省略時は200として扱います。本体のエラー結果によってPushを抑止した場合も、JSON-RPC応答の `result` は変更しません。

以前は数値・真偽値・配列・オブジェクトも文字列化していたため、その文字列形式を前提にしたクライアントは修正が必要です。スクリプトが `JSON.stringify(...)` で文字列を返し、クライアントが `JSON.parse(response.result)` で復元する構成は引き続き使用できます。

JSON-RPCの `checkOnly` 成功時にはチェック結果を返します。チェックのstatusが204・205・304の場合は外側のHTTPだけ200にし、結果内のstatusを維持して応答本文を返します。

JSON-RPCでも `paramCheck` と `outCheck` を実行します。チェックが `success: true`（`status` は200〜599の整数）を満たさなかった場合、HTTP 200で次のJSON-RPCエラーを返します。`id` はリクエストの値を保持し、`error.code` は `-32000`、`error.message` は `paramCheck rejected` または `outCheck rejected` です。元のチェック結果は `error.data` に保持します。

```json
{
  "jsonrpc": "2.0",
  "error": {
    "code": -32000,
    "message": "paramCheck rejected",
    "data": {
      "success": false,
      "status": 403,
      "result": "denied"
    }
  },
  "id": 1
}
```

`paramCheck` の拒否時は本体とPushを実行しません。`outCheck` の拒否時は実行済みの本体結果を返さず、Pushも実行しません。チェックスクリプトの例外や不正な戻り値も同じエラー形式となり、`error.data.status` は `500`、`error.data.result.message` に詳細が入ります。

`nyan_mode=checkOnly` では本体とPushを実行せず、成功時はチェック結果の `status` をHTTPステータスにし、チェック結果オブジェクトをJSON-RPCの `result` に格納します。ただし、`status` が204・205・304の場合は外側のHTTPステータスだけ200に置き換え、結果内の `status` と応答本文を保持します。`paramCheck` 未設定時や不正なモード指定時はHTTP 400・`error.code:-32602` を返します。チェック拒否時は上記のエラー形式になります。

---

## JavaScriptのレスポンス形式（拡張）
通常HTTPのAPIでは、JavaScript が文字列を返した場合は従来どおり `text/html; charset=utf-8` として返します。`null` や `undefined` の場合は空ボディになります。
オブジェクトを返すと、HTTPレスポンスを制御できます。

```javascript
({
  status: 200, // 省略可（デフォルト200）
  headers: { "Cache-Control": "no-store" }, // 省略可
  contentType: "application/json; charset=utf-8", // 省略可
  body: { ok: true, items: [1, 2, 3] } // object/arrayはJSON化、stringはそのまま
});
```

`body` に配列やオブジェクトを指定した場合は JSON として返します。バイナリを返す場合は `body.encoding = "base64"` を指定します。

```javascript
const data = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAAC0lEQVR4nGP4DwQACfsD/fteaysAAAAASUVORK5CYII="; // 1×1 PNG
({
  status: 200,
  contentType: "image/png",
  body: { encoding: "base64", data: data }
});
```

### サンプルAPI
`api.json` には以下のサンプルを追加しています。

- `http://localhost:8009/sample/json`
- `http://localhost:8009/sample/png`（同梱scriptは `html/images/nyan.png` を読むため、利用者が画像を配置する必要があります。画像ファイルを用意せず試す場合は、上の埋込Base64のscriptを別APIとして使用してください）
- `schedule_debug_every_minute`（HTTP では公開されない定期実行ジョブ）

---

## 予約語
エンドポイント名や変数名など、`nyan` で始まる名前は予約語になりますので使用しないでください。`nyan`, `nyan-rpc` は固定ルートで使われます。`api` は `nyanAllParams` で呼び出し先 API 名に使う予約パラメータです。


<a id="nyancallmcp"></a>

## 外部MCPクライアント: nyanCallMCP

サーバー側Gojaから、管理者が登録した接続ID・ツールを同期呼出しします。機能は既定で無効です。`nyanCallMe` と既存のMCP **server** 機能は変更しません。

```javascript
const result = nyanCallMCP({
  connection: "inventory-read",
  tool: "lookup_stock",
  arguments: { sku: "CAT-001" },
  options: { timeoutMs: 3000 }
});
if (result.resultType === "input_required") {
  throw new Error("追加入力が必要です。自動継続しません。");
}
if (result.isError === true) {
  // ツール自身の失敗。外部処理の取消しを意味しません。
  throw new Error("参照処理を完了できませんでした。");
}
if (!Object.prototype.hasOwnProperty.call(result, "structuredContent")) {
  throw new Error("構造化結果がありません。");
}
// false / 0 / null / 空文字列も存在する値として扱います。
const data = result.structuredContent;
```

### 契約

- 引数は1つのオブジェクト。`connection` と `tool` は必須の文字列です。URL・コマンド・ヘッダー・資格情報をJSから指定できません。
- `arguments` はJSON互換objectで、省略時は `{}`。トップレベルarray/null、関数、undefined、BigInt、NaN/Infinity、安全な整数範囲を超える数、循環参照、getter、toJSON、Proxy、疎配列、Symbol、Dateなどは拒否します。通常のJS Numberの小数精度は変わりません。
- `options` は省略可。`timeoutMs` は正の整数のみ。未知キーを拒否します。指定が管理者上限を超える場合はエラーです。
- 戻り値は `tools/call` の **result全体** をJSON解析したJSオブジェクトです。`content` の順序・image/audio/resource等・annotations・`_meta`・拡張フィールドを保持します。`content[].text` のJSON文字列を自動解析しません。resource URIを自動取得しません。
- `structuredContent` の省略と明示的nullを区別します。2025-06-18接続はobjectのみ、2026-07-28接続は任意のJSON値を受け付けます。
- `isError:true` は例外にせず結果として返します。`input_required` も未完了の結果として返し、自動回答・継続・再送はしません。
- 通信/JSON-RPC/schema/許可/上限違反は `NyanMCPError` をthrowします。`code`、`executionState`、`connection`、`tool`、`correlationId`、必要に応じて `rpcCode` / `httpStatus` を持ちます。メッセージに外部エラー本文や資格情報を含めません。
- `executionState:"not_sent"` はtools/call送信前の拒否、`"unknown"` は送信を試みた後です。timeoutや結果検証失敗でも外部処理は成功している可能性があります。**自動再試行は0回**です。

主なcode: `INVALID_ARGUMENT`, `CONNECTION_NOT_ALLOWED`, `CALLER_NOT_ALLOWED`, `TOOL_NOT_ALLOWED`, `INPUT_SCHEMA`, `OUTPUT_SCHEMA`, `AUTH_REQUIRED`, `TRANSPORT`, `MCP_RPC`, `PROTOCOL_VERSION`, `UNSUPPORTED_RESULT`, `NUMBER_RANGE`, `RESULT_TOO_LARGE`, `TIMEOUT`, `CANCELLED`, `BUSY`, `QL_TRANSACTION`, `RENDER_WRITE_FORBIDDEN`。

### 起動設定

接続設定は、NyanPUI本体の **`config.json` の `mcpClient.connections`** に記述します。MCP専用の設定ファイルは使用しません。設定は起動時に一度だけ読み、`mcpClient`が未指定・null、または`connections`が空なら全接続を拒否します。`mcpClient`内の未知キー・不正値・存在しない許可スクリプト・不適切な秘密ファイルは起動エラーです。既存のapi.jsonのhot reloadと独立しており、MCP接続設定の変更は再起動が必要です。

同梱の`config.json`では、次のように接続を空にしてあります。

```json
{
  "mcpClient": {
    "connections": {}
  }
}
```

以下のHTTP・stdioの設定例から、使用する接続方式の `mcpClient` 項目を既存の `config.json` へ統合してください。パス・ツール名・接続先は環境に合わせて編集してください。

以前の`NYAN_MCP_CONFIG`環境変数は使用しません。既存の専用設定を移行する場合は、その`connections`を`config.json`の`mcpClient.connections`へ移してください。

| フィールド | 意味 |
|---|---|
| connections | `mcpClient`直下に置く、接続IDをキーとするobject（最大64接続） |
| transport | `streamable_http` または `stdio` |
| allowedScripts | 呼出し元本体JSの絶対パス。symlink解決後のパスを照合。API名や引数のuserIdで権限を選ばない |
| tools | 正確なtool名 → `{ "readOnly": true/false }`。実行権限と参照/更新の管理者宣言 |
| protocolVersions | `2025-06-18` / `2026-07-28` の明示許可リスト |
| credentialMode | 初期版は `service` のみ。利用者別資格情報を黙ってサービス主体へ代替しない |
| timeoutMs / maxTimeoutMs | 既定30,000 / 上限120,000ミリ秒。親contextの期限を優先 |
| maxInputBytes / maxResultBytes | 接続ごとに整数バイト数で指定。既定1 MiB / 8 MiB。指定範囲はそれぞれ1〜1,048,576 / 256〜8,388,608。省略・0は既定値 |
| maxConcurrent | 接続単位で既定4、最大32。同一プロセス全体でも32。待機キューなし、超過はBUSY |
| allowQLRead | QLから参照を許可する明示フラグ。既定false |

`allowedScripts` はサービス主体の**スクリプト単位の権限**です。エンドユーザーの認可は既存のAPI認証・paramCheck等で実施してください。同じスクリプトが複数APIから利用される場合、その全経路が許可対象になります。includeは本体スクリプトの権限で実行されます。利用者別の資格情報選択・自動OAuthは未対応です。

例えば接続IDが`inventory-read`の場合、結果サイズの上限は`config.json`の`mcpClient.connections.inventory-read.maxResultBytes`で指定します。`1048576`なら1 MiBです。

#### Streamable HTTP

`config.json` に統合する設定例です。

```json
{
  "mcpClient": {
    "connections": {
      "inventory-read": {
        "credentialMode": "service",
        "allowedScripts": [
          "/opt/nyan/NyanPUI/javascript/mcp_lookup.js"
        ],
        "tools": {
          "lookup_stock": {
            "readOnly": true
          }
        },
        "protocolVersions": [
          "2025-06-18",
          "2026-07-28"
        ],
        "timeoutMs": 3000,
        "maxTimeoutMs": 3000,
        "maxInputBytes": 1048576,
        "maxResultBytes": 8388608,
        "maxConcurrent": 4,
        "allowQLRead": false,
        "transport": "streamable_http",
        "url": "https://mcp.example.invalid/mcp",
        "bearerTokenFile": "/opt/nyan/secrets/mcp-token"
      }
    }
  }
}
```

- `url`: 固定のscheme/host/port/path。HTTPSが既定。userinfo/query/fragmentは拒否します。
- `allowHTTP:true`: 管理者がHTTPを明示許可する場合のみ。ローカル試験例以外ではHTTPSを使用してください。
- `allowedCIDRs`: 省略時は公開宛先のみ。設定すると**そのCIDRに含まれるIPだけ**に接続します。loopback/privateネットワークには明示許可が必要です。metadata/link-local/unspecified/multicastはCIDRで許可しても拒否します。
- DNSの全解決結果を検証し、そのIPへ直接接続するため検証後に再解決しません。TLS検証は有効。redirect・環境proxyは使いません。ブラウザーから受けたAuthorization/Cookieを転送しません。
- `bearerTokenFile`: 任意。絶対パスの通常ファイル。Unixではowner以外の権限がないもの（例0600）を要求します。WindowsではGoの権限ビットからACLを判定できないため、管理者がACLでアクセスを制限してください（アプリはACLを検証しません）。`environmentFiles` にも同じ規則を適用します。最大8 KiB、1行の既存トークンを参照します。呼出しごとに再読込するので次回呼出しから更新が有効です。設定例に実トークンを書かないでください。
- JSONとSSEの応答に対応。初期版はSSEの応答ストリーム完了までバッファし、進捗UIは提供しません。展開後の応答全体に上限を適用します。永続GET/SSE、再接続、旧HTTP+SSE transportは使いません。

#### stdio

`config.json` に統合する設定例です。

```json
{
  "mcpClient": {
    "connections": {
      "inventory-read": {
        "credentialMode": "service",
        "allowedScripts": [
          "/opt/nyan/NyanPUI/javascript/mcp_lookup.js"
        ],
        "tools": {
          "lookup_stock": {
            "readOnly": true
          }
        },
        "protocolVersions": [
          "2025-06-18",
          "2026-07-28"
        ],
        "timeoutMs": 3000,
        "maxTimeoutMs": 3000,
        "maxInputBytes": 1048576,
        "maxResultBytes": 8388608,
        "maxConcurrent": 4,
        "allowQLRead": false,
        "transport": "stdio",
        "executable": "/opt/nyan/bin/inventory-mcp",
        "args": [],
        "directory": "/opt/nyan/mcp-work",
        "environmentFiles": {
          "INVENTORY_TOKEN": "/opt/nyan/secrets/inventory-token"
        }
      }
    }
  }
}
```

- `executable`: 管理者管理の実行可能ファイルの絶対パス。Unixでは通常ファイル・実行権限あり・group/other書込不可を要求します。Windowsでは通常ファイルの `.exe` に限定し、管理者がACLで書き込みを制限してください（アプリはACLを検証しません）。symlinkは起動時に固定します。
- `args`: 固定引数のみ（最大64）。`directory`: 固定した絶対作業ディレクトリ。
- shell・パッケージrunner・主要な汎用インタープリターを実行対象に指定できません。シェル文字列を組み立てません。
- 親プロセスの環境変数を引き継ぎません。`environmentFiles` は環境変数名→秘密ファイルの絶対パス。必要な値だけを設定し、PATH/HOME/LD_*/DYLD_*などを拒否します。
- 呼出しごとに専用プロセスを起動し、完了/取消時に終了してWaitします。Unixでは専用プロセスグループも終了させます。stdoutはMCP専用、stderrは保存せず破棄します。stdio入力にはフレーム上限と1セッション最大4×maxResultBytesの受信量上限があります。
- この機能はOSサンドボックスではありません。信頼するMCP実行ファイルを低権限アカウントで動かし、必要なCPU/メモリ/ファイル/ネットワーク制限はOSやコンテナーで設定してください。任意の子プログラムを安全化する保証はありません。

### 検証・互換性

公式 [Go SDK v1.7.0](https://github.com/modelcontextprotocol/go-sdk/tree/v1.7.0) を固定依存に追加しています（SDKの最小Goは1.25、製品はGo 1.27.4）。SDKの対応版全てをこの製品で許可するわけではありません。

2026-07-28は `server/discover` と要求メタデータ、2025-06-18はSDKによる旧版 `initialize` → `notifications/initialized` を使います。交渉版が接続設定の許可版でなければ `PROTOCOL_VERSION` でtools/call前に停止します。SDKが先に選んだ未許可版から、独自の再交渉・暗黙ダウングレードはしません。

呼出しごとにtools/listをページングし、管理者許可と入力schemaを両方確認します。成功結果にoutputSchemaがあればstructuredContentの存在と型を検証します。isErrorには成功schemaを適用しません。schemaの外部URL/file参照は取得しません。JSON Schemaは既存のsanthosh-tekuri/jsonschema v6.0.3を使用します。

接続・認証・schemaの共有キャッシュはありません。Goja VMを別goroutineから操作しません。JSONの深さ64・ノード数100,000を制限し、数値範囲の逸脱は丸めず拒否します。入力はUTF-8 JSON化後、結果は展開済みwire応答で上限を確認します。

監査ログは製品・設定済み接続/ツール・呼出し元・版・分類・経過時間、例外ログは相関IDを記録します。引数/結果全文・資格情報・サーバーエラー本文・stderrは記録しません。アプリ側が結果をconsole.logする場合は別扱いです。ログ保持期間は既存ログ設定・運用方針に従います。

### 期限と未対応事項

親HTTP要求の取消・schedule削除・アプリのSIGINT/SIGTERMをMCP I/Oに伝えます。アプリ終了時は最大2秒だけMCPの解放を待ち、元のシグナル終了へ戻ります。取消は外部処理のrollbackを意味しません。JS全体の任意処理やschemaコンパイルを強制中断する機能ではありません。

HTTPセッション終了のDELETEとその応答本文の読み取りにも、呼出し全体の期限・取消を適用します。終了処理中に期限切れ・取消になった場合も、既に取得・検証済みのツール結果は保持します。ツール呼出し中のtimeoutは `TIMEOUT` / `executionState:"unknown"` のまま返し、再送しません。

未対応: 利用者別資格情報、OAuth同意/更新UI、sampling、elicitation自動回答、input_requiredの継続UI、進捗UI、共有session/cache、キュー・outbox・永続worker・結果照会・冪等性キー管理・自動補償、OS資源制限の自動設定。WebSocketバックグラウンド処理の切断/設定変更は専用の親MCP取消に未接続で、呼出しの期限とアプリ停止で終了します。既存のHTTP/ファイル/host実行関数を含め、信頼できないJSを隔離する仕組みではありません。

外部実行とDB commitは一体ではなく、障害後の結果不明・重複は接続先の契約と業務設計で扱います。scheduleの存在やこのクライアントをもってexactly-onceを保証しません。

### 開発・試験

`main.go` の `BEGIN shared nyanCallMCP` ブロックと `main_test.go` の共通適合テストは、関連製品との契約確認に使用します。設定読み込みは本製品の`config.json`へ統合しています。独立リポジトリと本体実装をmain.goへ集約する方針に従い、初期版は共有モジュールへの物理分割を行っていません。

```sh
go test -run '^(TestNyanMCP|TestMCPClientConfig)' -count=1 ./...
go test -race -run '^(TestNyanMCP|TestMCPClientConfig)' -count=1 ./...
go test ./...
go build -o /tmp/nyan-mcp-check main.go
```

試験はhttptestのランダムloopbackポートとテストバイナリのstdio子プロセスを利用し、実MCPサービスや資格情報を必要としません。テストバイナリを既存の実行ファイルへ上書きしないでください。

### NyanPUIでの利用

HTMLファイルを伴う描画はreadOnly:trueのツールだけを許可し、更新系はRENDER_WRITE_FORBIDDENになります。この制限はnyanCallMe経由の内部APIにも引き継ぎます。HTMLを指定しないAPIであっても、画面の再描画用処理に更新系MCPを置かないでください。更新は認証・認可済みの明示操作専用APIに分離し、二重送信対策を業務側で用意してください。

JS全体のDBトランザクションはありません。schedule削除時のMCP取消を実装していますが、外部副作用のrollbackやexactly-onceは保証しません。
