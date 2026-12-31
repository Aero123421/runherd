# Runherd

GitHub Actions と GitLab CI のジョブを、手元の Mac・Windows・Linux マシンで動かすための基盤です。ジョブごとに専用の仮想マシン
(VM)を用意し、終わったら捨てます。キャッシュはそのすぐ隣にある速いディスクに置きます。

[English](README.md)

```yaml
jobs:
  test:
    runs-on: runherd-linux   # ubuntu-latest の代わりに書くだけ
```

- **何台でも1つにまとめて使える。** サーバー、Mac、机の下の PC に、プログラムを1つ入れるだけです。各マシンは LAN 内のサーバー
  1台へ外向きに接続するだけなので、ポートを開ける必要も共有ストレージもいりません。
- **毎回まっさらな VM。** 前のジョブのものは何も残りません。ジョブはインターネットには出られますが、社内や家の LAN には
  入れません。
- **キャッシュがすぐ隣にある。** `actions/cache` と、それを使うアクションがそのまま動きます。よく使うものは SSD、残りは HDD に
  置き、マシン同士でもコピーし合います。初期設定ではリポジトリごとに分かれています。
- **普段使いの PC も参加できる。** 誰も使っていない間だけ、夜だけ、といった動かし方ができ、使わせる CPU とメモリも決められます。
- **個人でも組織でも。** GitHub の個人アカウントと組織、GitHub Enterprise Server、GitLab を、同じマシン群で動かせます。
- **会社で必要なもの。** シングルサインオン、役割ごとの権限、改ざんがわかる監査ログ、KMS や HSM での鍵管理、PostgreSQL を使った
  待機サーバー、Prometheus のメトリクス。

> [!NOTE]
> できたばかりです。本番で頼る前に[どこまで試してあるか](#どこまで試してあるか)を見てください。

## はじめかた

最初の1台(Linux か Mac)で:

```bash
curl -fsSL https://raw.githubusercontent.com/Aero123421/runherd/main/install.sh | sh
```

```bash
sudo runherd setup   # Mac では sudo なし
```

サーバーが動き出し、このマシンでジョブを動かせるようになり、GitHub とつなぐためのアドレスが表示されます。最後に、ワークフローの
`runs-on` に何と書けばよいかも表示されます。メモリが 12 GB 以上なら `runherd-linux` や `runherd-macos`、8 GB なら
`runherd-linux-small` や `runherd-macos-small` です。最初だけはイメージを作るので、ジョブが始まるまで数分かかります。

Windows、パッケージ、各 OS で必要なものは[インストール](docs/install.md)(英語)にあります。

### マシンを増やす

サーバーで:

```bash
sudo runherd machine add
```

表示されたコマンドを、増やしたいマシンで実行します。誰かの普段使いの PC なら、どれだけ使ってよいかを足します。

```bash
sudo runherd join TOKEN --shared --cpu 4 --memory 8GiB
```

## 普段の使いかた

することはほとんどありません。結果はいつもどおり GitHub や GitLab のログに出ます。様子を見たいときは:

| | |
|---|---|
| `runherd status` | 動いているもの、待っているもの、対処が必要なことと直し方 |
| `runherd job show ID` | ジョブが待っている理由 |
| `runherd machine drain NAME` | マシンをいじる前に、今のジョブだけ終わらせる |
| `runherd pause` | 全体で新しいジョブを始めない。動いているジョブは続く |
| `runherd doctor` | このマシンの問題を調べる |
| `runherd ui` | 同じことをブラウザで |

どのコマンドも `--json` で JSON を返すので、スクリプトや AI エージェントからも使えます。

![管理画面。実行中のジョブと 3 台のマシンが並び、1 台は持ち主が使っているので休んでいる](docs/overview.png)

## 各マシンで動くもの

| マシン | 必要なもの | 動く VM |
|---|---|---|
| Linux(x64、arm64) | KVM と QEMU | Linux |
| Apple シリコンの Mac | [Tart](https://tart.run) | macOS と Linux |
| Windows 11 Pro か Windows Server(x64) | Hyper-V | Windows と Linux |

VM の大きさは[サイズ](docs/configuration.md#sizes-images-and-warm-vms)で選べ、自分で決めることもできます。

## どこまで試してあるか

| | |
|---|---|
| 試したこと(Linux) | 本物の仮想マシンでジョブを最初から最後まで(キャッシュ、ボリューム、Docker、途中での各部品の再起動)、インストールと更新。`actions/cache`、BuildKit、gitlab-runner は本物、GitHub と GitLab 自体は代役 |
| まだ試していないこと | 本物の GitHub と GitLab のジョブ、Mac、Windows、Kubernetes でのサーバー、実機での速さ |

動かなかったときも、動いたときも、[Issue](https://github.com/Aero123421/runherd/issues) で教えてもらえると助かります。

## ドキュメント(英語)

- [インストール](docs/install.md)、更新、バックアップ、削除
- [GitHub](docs/github.md): 個人、組織、フォーク、GitHub Enterprise Server
- [GitLab](docs/gitlab.md)
- [キャッシュ](docs/cache.md): `node_modules` をもっと速く、HDD、共有
- [イメージ](docs/images.md): 自分用のツール、macOS、Windows
- [会社で使う](docs/enterprise.md): サインイン、役割、監査、鍵、待機サーバー、ネットワーク
- [設定](docs/configuration.md): すべての項目
- [仕組み](docs/architecture.md)と[脅威モデル](docs/threat-model.md)

## ライセンス

[Apache 2.0](LICENSE)。Mac では Tart という別のプログラムを呼び出します。Tart には独自の
[ライセンス](https://github.com/openai/tart/blob/main/LICENSE)があり、利用者が自分でインストールします。
