# インストール

← [README](../../README.ja.md)

## インストール

### リリース済みバイナリ (推奨)

Linux / macOS で最新版を `/usr/local/bin/mping` にインストールする最も簡単な方法は `curl` を使う方法です:

```bash
curl -fsSL https://raw.githubusercontent.com/nagayon-935/mping/main/install.sh | sudo sh
```

OS とアーキテクチャ (`linux` `amd64`/`arm64`, `darwin` `arm64`) を自動判定し、GitHub Releases から最新版のアーカイブを取得して `/usr/local/bin/mping` に配置したうえで、必要な権限（Linux は `setcap`、macOS は `setuid` + コード署名）を設定します。

オプション指定の例:

```bash
# 特定バージョンをインストール (vX.Y.Z は Releases ページのタグに置き換え)
curl -fsSL https://raw.githubusercontent.com/nagayon-935/mping/main/install.sh | sudo MPING_VERSION=vX.Y.Z sh

# インストール先ディレクトリを変更
curl -fsSL https://raw.githubusercontent.com/nagayon-935/mping/main/install.sh | sudo INSTALL_DIR=/opt/mping/bin sh

# Linux で setcap が無い環境で setuid を明示的に許可
curl -fsSL https://raw.githubusercontent.com/nagayon-935/mping/main/install.sh | sudo sh -s -- --allow-setuid
```

#### 手動でアーカイブをダウンロードする場合

[Releases](https://github.com/nagayon-935/mping/releases) ページから対応プラットフォームのアーカイブをダウンロードして展開し、同梱の `install.sh` を実行します。Windows で動作させたい場合は、WSL 上で Linux 版を実行してください。

このガイドは現在のソースツリーの機能を説明しています。リリース済みバイナリはバージョンによって機能が異なるため、記載内容と同じ実装を使う場合は、このソースツリーからビルドしてください。以下のコマンドは最新リリースのタグを取得してダウンロードします。別のバージョンを使う場合は、`VERSION=` の行をそのタグの指定に置き換えてください。

#### Linux (amd64)

```bash
# 最新バージョンのダウンロードと展開
VERSION=$(curl -fsSLI -o /dev/null -w '%{url_effective}' https://github.com/nagayon-935/mping/releases/latest | sed 's#.*/##')
curl -fLO "https://github.com/nagayon-935/mping/releases/download/${VERSION}/mping-${VERSION}-linux-amd64.tar.gz"
tar -xzf "mping-${VERSION}-linux-amd64.tar.gz"

# インストール (setcap で CAP_NET_RAW を付与)
sudo ./install.sh
```

#### Linux (arm64 — Raspberry Pi, AWS Graviton など)

```bash
VERSION=$(curl -fsSLI -o /dev/null -w '%{url_effective}' https://github.com/nagayon-935/mping/releases/latest | sed 's#.*/##')
curl -fLO "https://github.com/nagayon-935/mping/releases/download/${VERSION}/mping-${VERSION}-linux-arm64.tar.gz"
tar -xzf "mping-${VERSION}-linux-arm64.tar.gz"
sudo ./install.sh
```

#### macOS (Apple Silicon)

```bash
VERSION=$(curl -fsSLI -o /dev/null -w '%{url_effective}' https://github.com/nagayon-935/mping/releases/latest | sed 's#.*/##')
curl -fLO "https://github.com/nagayon-935/mping/releases/download/${VERSION}/mping-${VERSION}-darwin-arm64.tar.gz"
tar -xzf "mping-${VERSION}-darwin-arm64.tar.gz"
sudo ./install.sh
```

`install.sh` はバイナリを `INSTALL_DIR` (デフォルト: `/usr/local/bin`) にコピーし、OS に応じて権限を設定します:

* **Linux**: `setcap cap_net_raw+ep` を付与。`setcap` が無い場合は `libcap2-bin` (Debian/Ubuntu) または `libcap` (Fedora/Arch) をインストールし、`sudo ./install.sh` を再実行してください。setuid を明示的に許可するには `sudo ./install.sh --allow-setuid` または `sudo MPING_ALLOW_SETUID=1 ./install.sh` を実行します。
* **macOS**: `chown root` + `chmod u+s` で setuid を付与

あわせて、zsh / bash の設定ファイルに [TAB 補完](./usage.md#シェル補完)の設定を追記します（`MPING_NO_COMPLETION=1` で無効化）。

インストール先を変更する場合:

```bash
sudo mkdir -p /opt/mping/bin
sudo INSTALL_DIR=/opt/mping/bin ./install.sh
export PATH="/opt/mping/bin:$PATH"
```

インストール後は `sudo` なしで実行できます:

```bash
mping google.com 1.1.1.1
```

### ソースコードからビルド

**必須要件:** Go 1.26.11 以上

```bash
git clone https://github.com/nagayon-935/mping.git
cd mping
```

#### make を使ったビルド

```bash
# ビルドのみ
make build

# ビルド + インストール (macOS は setuid、Linux は setcap)
make install
```

`make install` はバイナリを再ビルドし、`sudo ./install.sh` を実行します。デフォルトの配置先は `/usr/local/bin/mping` で、上記のOS別の権限を設定します。PATH内で別の `mping` が先に見つかる場合は、そのバイナリが起動するため、`type -a mping` で確認してください。古いバイナリを移動・削除した後は、`hash -r` でシェルのコマンドキャッシュを消します。

#### go build を使ったビルド

```bash
go build -o mping ./cmd/main
sudo ./install.sh
```
