# インストールと運用（フェーズ1：庁舎内LAN）

> **2026-12-11 庁内中心への修正（以下と食い違う旧前提より優先）**
>
> フェーズ1は1組織の内部ネットワーク専用で、ログインは自組織職員だけ。内部は部・課・係・出先の階層、外部はアカウントのない相手先マスタ。役割は管理者／職員／閲覧者で、権限は取りまとめ部署・担当部署・関係者という案件との関係で決まる。案件は庁内照会、外部からの受照会（複数部署、庁内期限と外部提出期限、受付→庁内集約・作成中→決裁中→提出済）、外部への発照会（記録。外部は回答・質疑にログインせず、職員が催促・受領を記録し代理入力を明示・監査する）の3種類。既存の direction は状態遷移の軸として残し、kind を庁内／外部の軸として足した。親部署に子部署案件の暗黙閲覧権はない。自治体間接続は将来のフェーズ2で、LGWAN／ISMAP適合は主張しない。

Shokai を庁舎内LANのサーバ1台に導入し、日常運用するための手順です。専門知識は前提としません。サーバの用意を除き、作業は30分以内を目安にしています。

設計の前提は `docs/architecture.md` §2・§6 です。本書は現行バージョンの実装に即して書いてあり、設計のみで未実装のものはその旨を明記しています。

## 1. 前提

- 庁舎内LANに置くサーバ1台（Linux または Windows、常時起動できるもの）
- サーバには Go やデータベース等の追加ソフトは**不要**です。Shokai は実行ファイル1本で動き、データは SQLite ファイルと、同じデータディレクトリ内の `attachments/`（添付ファイル）に収まります
- 利用者は庁舎内LANにつながったPCのブラウザから使います。インターネット接続は不要です
- サーバの時計は庁内NTP等で正しい時刻に同期しておいてください（ログインセッションや監査ログの時刻はサーバ時刻を使います）

## 2. 実行ファイルの入手と配置

配布されている実行ファイルを使うか、ソースからビルドします。

ビルドする場合（ビルドするPC側に Go 1.23 以降が必要）:

```sh
git clone https://github.com/takirenta/shokai.git
cd shokai
CGO_ENABLED=0 go build -o shokai ./cmd/shokai
```

配置例（Linux）:

```sh
sudo mkdir -p /opt/shokai /var/lib/shokai
sudo cp shokai /opt/shokai/shokai
sudo chmod +x /opt/shokai/shokai
# 実行専用ユーザーを作り、データディレクトリの所有者にします
sudo useradd --system --home /var/lib/shokai shokai
sudo chown shokai:shokai /var/lib/shokai
```

- `/opt/shokai/` … 実行ファイルの置き場所
- `/var/lib/shokai/` … データディレクトリ。`shokai.db`（データベース本体）と、添付ファイル用の `attachments/` がここに作られます

## 3. 初回起動と初期管理者の作成

まず手動で起動し、データベースが作られることを確認します:

```sh
sudo -u shokai /opt/shokai/shokai serve -addr :8080 -db /var/lib/shokai/shokai.db
```

初回起動時に `shokai.db` が自動生成され、必要なテーブルも自動で用意されます（マイグレーションの自動適用）。`Shokai を起動しました` と表示されたら、別の端末から Ctrl+C で止めてください。

次に、最初の管理者アカウントを作ります（サーバを止めた状態で実行します）:

```sh
sudo -u shokai /opt/shokai/shokai create-admin -db /var/lib/shokai/shokai.db \
  -email admin@example.jp -name 管理者 \
  -org-name 最初の部署名 -org-code 部署コード
```

- `-password` を省略すると初期パスワードが自動生成され、**一度だけ画面に表示**されます。控えて、本人に安全な方法で渡してください
- 初期パスワードは初回ログイン時に変更が強制されます
- 組織が既にある場合は `-org-name` / `-org-code` は不要です

再び起動し、ブラウザで `http://（サーバのアドレス）:8080` を開いて、管理者でログインできることを確認してください。次に管理画面で部・課・係の階層と外部機関マスタを登録してください（部署CSVも使えます）。利用者は有効な内部部署にだけ作成できます。外部機関にアカウントは作りません。

ファイアウォールで 8080/tcp の受信を許可することも忘れないでください（庁舎内LANからのみ許可する設定が前提です）。

## 4. サービスとして常駐させる

### 4.1 systemd（推奨、Linux）

`/etc/systemd/system/shokai.service` を作成します:

```ini
[Unit]
Description=Shokai 照会管理システム
After=network.target

[Service]
Type=simple
User=shokai
WorkingDirectory=/var/lib/shokai
ExecStart=/opt/shokai/shokai serve -addr :8080 -db /var/lib/shokai/shokai.db
Restart=on-failure
RestartSec=5

[Install]
WantedBy=multi-user.target
```

登録と起動:

```sh
sudo systemctl daemon-reload
sudo systemctl enable --now shokai
sudo systemctl status shokai      # 状態確認
journalctl -u shokai -f           # ログ確認
```

### 4.2 手動起動（簡易な方法）

systemd を使わない場合は、ログ出力先を指定してバックグラウンドで起動します:

```sh
sudo -u shokai nohup /opt/shokai/shokai serve -addr :8080 -db /var/lib/shokai/shokai.db \
  >> /var/lib/shokai/shokai.log 2>&1 &
```

注意：この方法ではサーバ再起動時に自動では立ち上がりません。再起動のたびに手動で起動し直してください。本番運用では 4.1 の常駐登録を推奨します。

## 5. HTTPS について

実行ファイル自体は HTTP で通信します。庁舎内LANでも HTTPS を推奨構成とします（設計書 §5.3）。方法は次のどちらかです。

1. **リバースプロキシで HTTPS 化する**：庁内で既に使っているリバースプロキシ（または Caddy / nginx 等）を Shokai の前段に置き、庁内PKI等の証明書で TLS を終端して、後段の Shokai（8080番）へ中継します
2. **LAN 内のみ HTTP で運用する**：庁舎内LANが十分に管理され、盗聴リスクを受け入れられる場合に限ります。この場合、パスワードとセッション情報は暗号化されずにLANを流れます。**この判断をした場合は、その理由を導入記録に残してください**

現行バージョンの注意点：セッションCookieの Secure 属性は、Shokai へのリクエスト自体が TLS のときにだけ付きます。方法1（プロキシで TLS 終端）の場合、この属性は付きません。庁内ポリシーで必須とされる場合は、プロキシ側で Cookie 属性を付与する設定を検討してください。

## 6. バックアップ

バックアップとは、次の取得を指します（設計書 §2.3）。

1. **データベースの整合性のある複製**
2. **データディレクトリ内の `attachments/` ディレクトリ全体**（添付ファイル本体。データベースにはファイル名などのメタデータだけが入ります）

### 6.1 取得方法

稼働中に取得する場合（推奨）：SQLite のオンラインバックアップで複製を作ります。サーバに `sqlite3` コマンドがある場合:

```sh
mkdir -p /var/lib/shokai/backups/20261210
sqlite3 /var/lib/shokai/shokai.db ".backup '/var/lib/shokai/backups/20261210/shokai.db'"
if [ -d /var/lib/shokai/attachments ]; then
  cp -a /var/lib/shokai/attachments /var/lib/shokai/backups/20261210/
fi
```

`sqlite3` コマンドが無い場合は、**サービスを停止してから**ファイルをコピーしてください:

```sh
sudo systemctl stop shokai
mkdir -p /var/lib/shokai/backups/20261210
cp /var/lib/shokai/shokai.db /var/lib/shokai/backups/20261210/shokai.db
if [ -d /var/lib/shokai/attachments ]; then
  cp -a /var/lib/shokai/attachments /var/lib/shokai/backups/20261210/
fi
sudo systemctl start shokai
```

注意：

- 稼働中に `shokai.db` をそのままコピーしないでください。書き込み途中の内容が混ざり、壊れた複製になることがあります
- `shokai.db-wal`、`shokai.db-shm` というファイルは稼働中の一時ファイルです。単体でコピーしても意味がありません。削除もしないでください（稼働中に消すとデータを失います）
- 複製はサーバの外（庁内のファイルサーバ等）にも1世代は置いてください。同じディスク上にしか無いと、ディスク故障で本体と一緒に失われます
- 毎日1回・世代を分けての取得（例：日次で7世代、週次で4世代）を目安にしてください

補助として、全データJSONエクスポートもデータの書き出しになります。ただし、これは実行した利用者が閲覧できる範囲の移行・参照用形式で、添付ファイル本体は含まれません。復旧には上記のデータベース複製と `attachments/` を使ってください。

### 6.2 復旧方法

1. サービスを停止する
2. 現在の `shokai.db` と `attachments/` を退避する（例：`shokai.db.broken`、`attachments.broken` に改名）
3. 同じ世代のバックアップから `shokai.db` と `attachments/` をデータディレクトリに戻す
4. サービスを起動し、ログインと案件の表示を確認する

## 7. アップデート

1. **必ず先にバックアップを取得する**（6.1）。データベースの形式変更（マイグレーション）は起動時に自動で適用されますが、**一度適用された変更を戻す機能はありません**。ロールバックには適用前のバックアップが必須です
2. サービスを停止する
3. 旧い実行ファイルを残したまま、新しい実行ファイルを配置する（例：旧を `shokai.old` に改名してから新しい `shokai` を置く）
4. サービスを起動する。起動時に未適用のマイグレーションが自動で適用されます
5. ログインできること、案件一覧が表示されること、画面の表示が崩れていないことを確認する

### 7.1 ロールバック（アップデートに失敗した場合）

1. サービスを停止する
2. 実行ファイルを旧いもの（`shokai.old`）に戻す
3. データベースと `attachments/` を、手順1で取得した**アップデート前のバックアップ**に戻す（6.2 と同じ手順）
4. サービスを起動し、動作を確認する

アップデート後に作成・変更されたデータは、バックアップ時点の状態に戻ります。その点を関係者に周知してから実施してください。

## 8. トラブルシューティング

| 症状 | 確認すること |
|---|---|
| 起動しない・すぐ終了する | 前面で手動起動してエラーを表示する（手順3のコマンド）。データディレクトリの書き込み権限（所有者が実行ユーザーか）を確認 |
| 「address already in use」と出る | 同じポートを別のプロセス（または二重起動した Shokai）が使っています。Shokai は1つのデータベースに対して1プロセスだけ起動してください |
| 「database is locked」と出る | 同じDBファイルに対して複数の Shokai が動いています。片方を止めてください |
| ログインできない（ロック表示） | ログイン失敗が続くと約10分間ロックされます。時間を置いて再試行してください |
| パスワードを忘れた | 本人確認のうえ、管理者が管理画面から再発行します。管理者自身が忘れた場合は、サーバ上で `shokai reset-password -db /var/lib/shokai/shokai.db -email ログインID` を実行します（再発行されたパスワードは次回ログイン時に変更が強制されます） |
| ログインできるのに案件が見えない | 仕様です。案件は「関係する組織（発出元・宛先）」と「関係者（ウォッチャー）」だけが見られます。所属組織が宛先に入っているか、関係者に登録されているかを確認してください |
| 画面が真っ白・表示がおかしい | ブラウザの再読み込み（強制リロード）を試し、サービスのログ（`journalctl -u shokai`）に template error 等が出ていないか確認してください |

運用上の禁止事項：

- 環境変数 `SHOKAI_DEV_AUTH` は開発専用です。**実運用では絶対に設定しないでください**（パスワード認証が無効化されます）
- データベースファイルを直接編集しないでください。データの修正は画面または管理コマンド経由で行います
