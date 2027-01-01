<div lang="ja">

<div align="center">

<img src="docs/images/logo.svg" width="88" alt="">

# Runherd

**GitHub Actions と GitLab CI を、手元のマシンで。**<br>ジョブごとに新しい VM を起動します。キャッシュは別のマシンでも再利用できます。

[![最新リリース](https://img.shields.io/github/v/release/Aero123421/runherd?color=ffc60a)](https://github.com/Aero123421/runherd/releases/latest)
[![CI](https://github.com/Aero123421/runherd/actions/workflows/ci.yml/badge.svg?branch=main)](https://github.com/Aero123421/runherd/actions/workflows/ci.yml)
[![Apache 2.0](https://img.shields.io/badge/license-Apache%202.0-17171a)](LICENSE)

[クイックスタート](#クイックスタート) · [仕組み](#仕組み) · [検証状況](#検証状況) · [ドキュメント](#ドキュメント) · [English](README.md)

</div>

![Runherd の管理画面。実行中のジョブ 4 件と、マシン 3 台の CPU・メモリ使用状況](docs/images/overview-ja.png)

この画面では、`rack-01` でビルドとテストを、`mac-mini` で iOS アプリのビルドを実行中です。
手元の `office-pc` は使用中のため、新しいジョブの受け付けを一時停止しています。

## クイックスタート

[Runherd v0.2.0](https://github.com/Aero123421/runherd/releases/tag/v0.2.0) は評価版です。
ここでは Linux マシン 1 台でサーバーを起動し、同じマシンでジョブを実行します。導入前に[検証状況](#検証状況)をご確認ください。

### 1. Runherd をインストールする

ここでは `runherd-linux` サイズの VM を動かすため、メモリ 12 GB 以上の Linux マシン（x64）を使います。
[必要なパッケージとディスク容量](docs/install.md#what-each-system-needs)を確認し、systemd、KVM（`/dev/kvm`）、QEMU 8.2 以降、nftables を用意してください。

```bash
curl -fsSL https://raw.githubusercontent.com/Aero123421/runherd/main/install.sh | sh
```

<details>
<summary>OS ごとの要件と、実行できる VM の種類</summary>

| ホスト | 必要なもの | ゲスト OS |
|---|---|---|
| [Linux（x64・arm64）](docs/install.md#linux-x64-arm64) | KVM、QEMU、nftables | Linux |
| [Apple シリコン搭載の Mac](docs/install.md#macos-apple-silicon) | macOS 26 以降、Tart、Softnet | macOS、Linux |
| [Windows（x64）](docs/install.md#windows-x64) | Hyper-V | Linux、[Windows（要イメージ作成）](docs/images.md#windows) |

Mac では上と同じインストーラーを使い、以降の Runherd コマンドは `sudo` を外して実行します。
Windows では[既知の制限](#検証状況)を確認し、管理者権限で開いた 64 ビット版 PowerShell から[インストール](docs/install.md#install-the-program)します。以降のコマンドも同じ画面で `sudo` を外して実行します。

[サーバー専用のマシン](docs/install.md#the-first-machine)には仮想化環境は不要です。`runherd setup --server-only` で起動し、[ジョブを実行するマシンを追加](#マシンを追加する)します。

</details>

### 2. GitHub または GitLab に接続する

まず `runherd setup --check` で仮想化環境、空き容量、メモリを確認できます。
ログインや設定変更はありません。サーバー専用機では `--server-only` を付けます。

**GitHub Actions** を使う場合は、`sudo runherd setup` を実行し、表示された URL を開いて [GitHub App を作成してインストール](docs/github.md#connect)します。
セットアップの最後に表示されるサイズから 1 つ選び、`.github/workflows/` 内のワークフローで `runs-on` を変更します。

```diff
 jobs:
   test:
-    runs-on: ubuntu-latest
+    runs-on: runherd-linux
```

**GitLab CI** だけを使う場合は、まず `sudo runherd setup --no-github` を実行します。
[GitLab Runner と Runherd プラグインを設定](docs/gitlab.md#set-up)し、Runner に登録したタグを `.gitlab-ci.yml` で指定します。

```yaml
test:
  tags: [runherd-linux]
  image: node:24
  script: npm ci && npm test
```

### 3. 最初のジョブを確認する

いつもどおりワークフローやパイプラインを実行します。初回は VM イメージの準備に数分かかることがあります。
サーバーで `status` を実行するとジョブの状況がわかります。`ui` は管理画面に一度だけログインできる URL を表示します。

```bash
sudo runherd status
sudo runherd ui
```

ジョブの実行先は管理画面で、実行ログは GitHub や GitLab で確認できます。

<details>
<summary>トラブルシューティングとメンテナンスに使うコマンド</summary>

| 目的 | コマンド |
|---|---|
| ジョブが待機している理由を調べる | `sudo runherd job show ID` |
| 実行できる VM サイズを確認する | `sudo runherd size list` |
| 過去 7 日間のジョブ数と実行時間を確認する | `sudo runherd usage --window 7d` |
| HA 構成で現在のリーダーを調べる | `sudo runherd leader` |
| 手元のマシンを診断する | `sudo runherd doctor` |
| メンテナンス前に、対象のマシンで新規ジョブの受け付けを止める | `sudo runherd machine drain NAME` |
| 対象のマシンで受け付けを再開する | `sudo runherd machine resume NAME` |
| 全マシンで新規ジョブの受け付けを停止・再開する | `sudo runherd pause` または `sudo runherd resume` |

スクリプトでは `sudo runherd status --json` で状態を JSON として取得できます。

</details>

## 仕組み

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/images/how-ja-dark.svg">
  <img src="docs/images/how-ja-light.svg" width="100%" alt="Runherd サーバーが Linux サーバー、Mac mini、空いている PC にジョブを割り当てます。ジョブごとに専用の VM を使い、キャッシュはマシン間で共有します。">
</picture>

- **ジョブの割り当て**　サーバーが指定の [VM サイズ](docs/configuration.md#sizes-images-and-warm-vms)に合うマシンを選びます。そのマシンのエージェントが新しい VM を起動し、ジョブの終了後に削除します。
- **キャッシュの共有**　各マシンは[キャッシュ](docs/cache.md)をディスクに保存します。初期設定ではリポジトリごとに分かれており、別のマシンから転送中でも読み出せます。`actions/cache`、`setup-node`、BuildKit の `type=gha`、GitLab の `cache:` に対応しています。
- **ネットワーク**　各マシンは[プライベートネットワーク](docs/install.md#ports)経由でサーバーやほかのマシンに接続します。インターネットにポートを公開する必要はありません。

### マシンを追加する

追加するマシンに [Runherd をインストール](docs/install.md#install-the-program)し、`runherd join --check` で動作環境を確認します。
サーバーで `sudo runherd machine add` を実行すると、1 回だけ使える参加トークンが発行されます。
普段使いの Linux PC なら、次のコマンドを実行してからトークンを貼り付けます。

```bash
sudo runherd join - --shared --cpu 4 --memory 8GiB
```

この例では、全 VM の合計で CPU 4 個、メモリ 8 GiB まで使えます。
[`--shared`](docs/install.md#a-computer-that-somebody-works-with) を付けると、PC が 5 分間アイドル状態になった時点でジョブを受け付けます。
作業に戻ると、新しいジョブの受け付けを止め、実行中のジョブは優先度を下げて続行します。

## 検証状況

- **Linux**　GitHub と GitLab の模擬サービスを使い、実際の VM でジョブを実行しました。Linux マシン 2 台でキャッシュ転送とサーバーのフェイルオーバーも確認しました。
- **Windows**　実行ファイルは未署名です。[CI](https://github.com/Aero123421/runherd/actions/workflows/ci.yml) では Windows Server 2025 上でサービスのセットアップ、ローカル CLI からの接続、再起動、削除をテストしています。
- **未検証の範囲**　実際の GitHub や GitLab からのジョブ受信、macOS・Windows ホスト上の VM でのジョブ実行、実機での GPU パススルー、Kubernetes へのデプロイ。

## ドキュメント

| 目的 | ガイド（英語） |
|---|---|
| 導入・保守 | [配布物と検証方法](docs/releases/v0.2.0.md) · [インストール](docs/install.md) · [更新](docs/install.md#update) · [バックアップ](docs/install.md#back-up-and-restore) |
| ジョブの設定 | [GitHub Actions](docs/github.md) · [GitLab CI](docs/gitlab.md) · [VM イメージ](docs/images.md) · [Linux のキャッシュボリューム](actions/cache/README.md) |
| マシンの使い分け | [CPU 予約と優先度](docs/cpu.md) · [GPU の割り当て](docs/gpu.md) · [利用統計と参考料金](docs/usage.md) |
| データ転送 | [差分転送と並列取得](docs/peer-transfers.md) · [キャッシュの自動複製](docs/replication.md) |
| 運用 | [設定項目](docs/configuration.md) · [シングルサインオンと権限](docs/enterprise.md) · [高可用性](docs/ha.md) |
| 設計 | [アーキテクチャ](docs/architecture.md) · [脅威モデル](docs/threat-model.md) |

[ビルドとテスト](CONTRIBUTING.md) · [不具合の報告](https://github.com/Aero123421/runherd/issues) · [セキュリティ上の問題を非公開で報告](SECURITY.md)

Runherd のライセンスは [Apache 2.0](LICENSE) です。macOS では、[独自のライセンス](https://github.com/openai/tart/blob/main/LICENSE)で配布される Tart を別途インストールします。

</div>
