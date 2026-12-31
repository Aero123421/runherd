<div align="center">

<img src="docs/images/logo.svg" width="88" alt="">

# Runherd

**GitHub Actions と GitLab CI を、手元の Mac・Windows・Linux で動かす。<br>ジョブごとに新しい VM。キャッシュはすぐ隣に。**

[![CI](https://github.com/Aero123421/runherd/actions/workflows/ci.yml/badge.svg?branch=main)](https://github.com/Aero123421/runherd/actions/workflows/ci.yml)
[![ライセンス: Apache 2.0](https://img.shields.io/badge/license-Apache%202.0-17171a)](LICENSE)

[はじめかた](#はじめかた) · [ドキュメント](#ドキュメント) · [いまの状態](#いまの状態) · [English](README.md)

</div>

```diff
 jobs:
   test:
-    runs-on: ubuntu-latest
+    runs-on: runherd-linux
```

ワークフローの変更はこの 1 行だけです。結果はこれまでどおり、GitHub や GitLab のログに出ます。

## 仕組み

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/images/how-ja-dark.svg">
  <img src="docs/images/how-ja-light.svg" width="100%" alt="自分のネットワークにある Runherd のサーバーが、GitHub と GitLab へジョブを取りに行き、各マシンに割り振る。ジョブは 1 つずつ専用の VM で動く。各マシンがキャッシュを持ち、互いにコピーし合う。">
</picture>

1. サーバーが GitHub からジョブを受け取ります。GitLab のジョブは `gitlab-runner` が取り次ぎます。
2. 空いているマシンが新しい VM を起動し、そのジョブだけを動かします。
3. 終わったら VM を捨てます。キャッシュはマシンのディスクに残り、次のジョブが使います。

サーバーから GitHub へも、各マシンからサーバーへも、外向きに接続するだけです。インターネットに向けてポートを開ける必要はありません。

## Runherd の特徴

- **手元のマシンを 1 つにまとめて使える。** サーバーも Mac も机の下の PC も、プログラムを 1 つ入れるだけです。
- **毎回まっさらな VM。** 前のジョブの影響を受けません。ジョブはインターネットには出られますが、社内や家の LAN には、許可しない限り入れません。
- **キャッシュがインターネットを通らない。** `actions/cache`、`setup-node` などのキャッシュ、`type=gha` の Docker レイヤーがそのまま動きます。よく使うものは SSD、残りは HDD に置きます。初期設定ではリポジトリごとに分かれています。
- **普段使いの PC も参加できる。** 誰も使っていない間だけ、夜だけ、といった動かし方ができます。使わせる CPU とメモリも決められます。
- **個人でも会社でも。** 個人アカウント、組織、GitHub Enterprise Server、GitLab を同じマシン群で動かせます。シングルサインオン、役割ごとの権限、改ざんがわかる監査ログ、KMS や HSM での鍵管理、待機サーバー、Prometheus のメトリクスも[必要になったら使えます](docs/enterprise.md)。

GitHub のジョブのログの最後に、何が起きたかが出ます。たとえばこうです。

```text
Runherd: runherd-linux with 4 CPUs and 8 GiB of memory, started for this job only.
Runherd: the job used up to 3.2 of 8 GiB of memory.
Runherd: restored "npm-3f9a1c" (512 MiB) from this machine's SSD in 0.4 s.
```

## はじめかた

> [!IMPORTANT]
> 最初のリリースはまだ出ていません。それまでは、下のインストールのコマンドを実行してもダウンロードするものがありません。試すには[自分でビルド](CONTRIBUTING.md)してください。

**1. 最初のマシンに必要なものを確かめます。** Linux では KVM、QEMU、nftables、Mac では Tart と Softnet です。入れ方は
[インストール](docs/install.md#what-each-system-needs)にあります。

**2. インストールします。** Linux か Mac で:

```bash
curl -fsSL https://raw.githubusercontent.com/Aero123421/runherd/main/install.sh | sh
```

**3. 準備します。** サーバーが動き出し、このマシンでジョブを動かせるようになり、GitHub とつなぐためのアドレスが表示されます。

```bash
sudo runherd setup   # Mac では sudo なし
```

**4. `runs-on` を書き換えます。** そのマシンで使える名前が、準備の最後に表示されます。メモリが 12 GB 以上なら `runherd-linux` や
`runherd-macos`、8 GB なら `runherd-linux-small` や `runherd-macos-small` です。最初だけはイメージを作るので、ジョブが始まるまで数分かかります。

### マシンを増やす

サーバーで次を実行すると、増やしたいマシンで実行するコマンドが表示されます。

```bash
sudo runherd machine add
```

誰かの普段使いの PC なら、どれだけ使ってよいかを足します。

```bash
sudo runherd join - --shared --cpu 4 --memory 8GiB
```

コマンドを実行してから、参加トークンを標準入力に貼り付けます。こうすると、プロセス一覧にトークンが表示されません。

## 何がどこで動くか

| マシン | 必要なもの | 動く VM |
|---|---|---|
| Linux(x64、arm64) | KVM と QEMU | Linux |
| Apple シリコンの Mac | [Tart](https://tart.run) | macOS と Linux |
| Windows 11 Pro か Windows Server(x64) | Hyper-V | Windows と Linux |

VM の大きさは用意された[サイズ](docs/configuration.md#sizes-images-and-warm-vms)から選べます。CPU、メモリ、ディスクを自分で決めることもできます。

## 様子を見る・操作する

![管理画面。実行中のジョブと 3 台のマシンが並び、1 台は持ち主が使っているので休んでいる](docs/images/overview-ja.png)

| | |
|---|---|
| `runherd status` | 動いているもの、待っているもの、対処が必要なことと直し方 |
| `runherd job show ID` | ジョブが待っている理由 |
| `runherd machine drain NAME` | マシンをいじる前に、今のジョブだけ終わらせる |
| `runherd pause` | 全体で新しいジョブを始めない。動いているジョブは続く |
| `runherd doctor` | このマシンの問題を調べる |
| `runherd ui` | 管理画面を開く |

どのコマンドも `--json` で JSON を返すので、スクリプトや AI エージェントからも使えます。

## いまの状態

できたばかりで、本番で使った例はまだありません。

| | |
|---|---|
| **Linux で試した** | 本物の VM でジョブを最初から最後まで(キャッシュ、ボリューム、Docker、途中での各部品の再起動)。インストール、更新、削除。`actions/cache`、BuildKit、gitlab-runner は本物、GitHub と GitLab は代役 |
| **自動テストだけ** | macOS と Windows。VM の中でジョブを動かしたことはまだない |
| **試していない** | 本物の GitHub と GitLab のジョブ、Kubernetes でのサーバー、実機での速さ |

試した方は、うまくいったときも [Issue](https://github.com/Aero123421/runherd/issues) で教えてもらえると助かります。

## ドキュメント

すべて英語です。

| | |
|---|---|
| [インストール](docs/install.md) | 各 OS、更新、バックアップ、削除 |
| [GitHub](docs/github.md) | 個人、組織、フォーク、GitHub Enterprise Server |
| [GitLab](docs/gitlab.md) | `gitlab-runner` の準備 |
| [キャッシュ](docs/cache.md) | 何が速くなるか、`node_modules` をもっと速く、HDD、共有 |
| [イメージ](docs/images.md) | 自分用のツール、macOS、Windows |
| [会社で使う](docs/enterprise.md) | サインイン、役割、監査、鍵、待機サーバー、ネットワーク |
| [設定](docs/configuration.md) | すべての項目 |
| [仕組み](docs/architecture.md) | 各部品のつながり |
| [脅威モデル](docs/threat-model.md) | 何を誰から守るか、守らないものは何か |

## 開発に参加する

ビルドとテストのしかたは [CONTRIBUTING.md](CONTRIBUTING.md) にあります。セキュリティの問題は[非公開で](SECURITY.md)知らせてください。

## ライセンス

[Apache 2.0](LICENSE)。Mac では Tart という別のプログラムを呼び出します。Tart には独自の
[ライセンス](https://github.com/openai/tart/blob/main/LICENSE)があり、利用者が自分でインストールします。
