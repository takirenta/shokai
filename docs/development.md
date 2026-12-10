# 開発ガイド

Shokai の開発・動作確認の手順です。

## 前提

- Go 1.23 以降
- ネットワーク接続（初回ビルド時に SQLite ドライバ等のモジュールを取得するため）
- C コンパイラは不要です（SQLite ドライバは pure Go 実装の modernc.org/sqlite を使用し、CGO 無効でビルドします）

## ビルドと起動

```sh
make build        # ./shokai バイナリを生成
make demo         # デモデータを投入（空のDBの場合のみ）して http://localhost:8080 で起動
```

ブラウザで http://localhost:8080 を開くと案件一覧が表示されます。画面は Jira の操作モデルに寄せてあり、一覧のほかにステータス列のカンバン形式「ボード」があり、案件詳細はフィールドを右側に置き、コメントと監査ログを1つの「アクティビティ」欄に時系列で並べるイシュー形式になっています。

シードと起動を分ける場合:

```sh
./shokai seed -db shokai.db        # デモデータ投入（既存データがあれば何もしない）
./shokai serve -addr :8080 -db shokai.db
```

データは指定した SQLite ファイル1つにすべて入ります。初期化したい場合はファイルを削除してください。

## デモデータの内容

- 内部：環境部／環境政策課／企画係、廃棄物対策課、総務部／人事課、農林水産部／食の安全・地産地消課
- 外部マスタ（アカウントなし）：環境省、さくら市、北九州市、みどり市
- ユーザー：県庁職員5名
- 案件：庁内定期調査、複数部署の外部受照会、市町村への外部記録（代理入力済み1件）、庁内下書き

## 認証

本番用の認証（パスワード＋サーバ側セッション）が実装されています（設計は `docs/architecture.md` §3・§5）。

- パスワードは Argon2id でハッシュ化して保存します（平文では保持しません）
- セッションはサーバ側で保持し、有効期限は「最終アクセスから8時間」かつ「発行から24時間」の二重上限です。ログイン・パスワード変更のたびに再発行されます
- 全フォームにセッション紐付けの CSRF トークンを埋め込み、POST 時に検証します
- ログイン失敗が同一アカウント・同一送信元で続くと一時ロックされます（インメモリの簡易実装）
- 役割（管理者／職員／閲覧者）により、変更系操作と監査ログ閲覧を制御します

### デモユーザーのログイン

シードで投入されるユーザーは全員、ログインID＝メールアドレス、パスワード＝ `shokai-demo-1234` でログインできます（デモ専用です）。

| ユーザー | ログインID | 役割 |
|---|---|---|
| 山田 太郎（企画係） | yamada@aozora-city.example.com | 管理者 |
| 佐藤 花子（企画係） | sato@aozora-city.example.com | 職員 |
| 鈴木 一郎（廃棄物対策課） | suzuki@aozora-city.example.com | 職員 |
| 高橋 美咲（食の安全・地産地消課） | takahashi@aozora-city.example.com | 職員 |
| 田中 健（人事課） | tanaka@aozora-city.example.com | 職員 |

### 初期管理者の作成（実運用向け）

空のDBでは、CLI で最初の管理者を作成します。初期パスワードは初回ログイン時に変更が強制されます。

```sh
./shokai create-admin -db shokai.db -email admin@example.jp -name 管理者
# -password を省略するとランダムな初期パスワードが生成され、一度だけ表示されます
# 組織が1つも無い場合は -org-name 自治体名 -org-code 団体コード も指定できます
```

パスワードを忘れた利用者には、管理者が再発行します（次回ログイン時に変更が強制され、既存セッションは無効化されます）。

```sh
./shokai reset-password -db shokai.db -email user@example.jp
```

### 開発用ユーザー切り替え（DEV ONLY）

環境変数 `SHOKAI_DEV_AUTH=1` を付けて起動すると、パスワード認証を無効化し、画面右上のセレクトで操作ユーザーを切り替える開発用モードになります。**既定は無効です。実運用では絶対に有効化しないでください。**

```sh
SHOKAI_DEV_AUTH=1 ./shokai serve -seed
```

## ディレクトリ構成

```
cmd/shokai/          エントリポイント（serve / seed / create-admin / reset-password サブコマンド）
internal/auth/       パスワードハッシュ（Argon2id）とパスワードポリシー
internal/model/      ドメインの型とステータス定義・日本語ラベル
internal/store/      データ層（SQLite、マイグレーション、クエリ、シード）
  migrations/        スキーマ定義 SQL（ファイル名順に適用）
internal/web/        HTTP 層
  auth.go            認証・セッション・CSRF・役割チェック（開発用切り替えは SHOKAI_DEV_AUTH=1 のときだけ）
  server.go          ルーティングとテンプレート読み込み
  handlers.go        各画面のハンドラ
  templates/         サーバサイド描画テンプレート（バイナリに埋め込み）
docs/                ドキュメント
```

## よく使うコマンド

```sh
make fmt     # gofmt
make vet     # go vet
make clean   # バイナリと DB を削除
```

## マイグレーションの追加

`internal/store/migrations/` に `0004_xxx.sql` のような連番ファイルを追加してください。起動時に未適用分が自動で適用され、`schema_migrations` テーブルに記録されます。適用済みファイルの内容は変更しないでください。
