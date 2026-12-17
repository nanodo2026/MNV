# nd-v26bx 固件构建说明（本目录自此归本 agent 维护）

> 目录：`D:\frank\nanodo\nanodo-product\codex-nanodo\nanodo-add-mqtt-doubao\firmware-add-mqtt`
> 归属约定（2026-11-10 由 Frank 明确）：**Codex 的新代码不再放进本目录**。历史上 Codex 在这里干过大半，之后由本 agent 接手继续。任何从这里编出来、或要装到板上的产物，都必须在本文件登记。

## 1. 编译命令（唯一入口）

**日常最省事：双击 `build.bat`。** 它只做转发，调 `build.ps1`，双击后窗口会停住显示结果（体积 / md5 / sha256 / srcfp），按任意键关闭。命令行里也能用：

```bat
build.bat                       :: 自动名 nd-v26bx-<yyyyMMdd-HHmm>
build.bat nd-v26bx-smb-kvm      :: 指定名
```

PowerShell 里直接用 `build.ps1`（能力完全一样）：

```powershell
.\build.ps1                                        # 自动名 nd-v26bx-<yyyyMMdd-HHmm>
.\build.ps1 -Name nd-v26bx-smb-kvm-20261110        # 指定名（推荐：带上日期）
.\build.ps1 -Name foo -Vet                         # 先 go vet 再编
```

`build.bat` 内**不放任何编译参数**，编译规则只有一份，不会两边跑偏。原版仅 4 行（`set GOOS=linux` / `set GOARCH=arm` / `go build`，无 `-o`、无 `-trimpath`、无校验），2026-11-10 已被替换，要还原照抄回去即可。


脚本固定注入的环境（与线上固件一致，不要手工改）：

```
GOTOOLCHAIN=local
GOOS=linux  GOARCH=arm  GOARM=7  CGO_ENABLED=0
go build -trimpath -o <Name> .
```

`-trimpath` 使二进制里**不含** `vcs.revision` / `vcs.time`，事后无法靠版本号认身份，只能靠体积 + md5/sha256 + 源码指纹。这就是必须登记的原因。

脚本每次会打印体积 / md5 / sha256 / `srcfp`（源码指纹 = 所有 `.go` 与 `go.mod` 的逐个 sha256 汇总），写出 `<Name>.sha256`，并在第 4 节末尾追加一行。

## 2. 命名规则

```
nd-v26bx-<用途>-<YYYYMMDD>[-<HHmm>]
```

- **禁止**再用 `xxx-new` / `xxx-new2` / `xxx-bak` 这类无信息量的名字。历史上正是因为两边都用同名 `nd-v26bx-smb-kvm-test-new` 互相覆盖，才出现过“板上跑的是谁编的说不清”。
- 每个产物旁边必须有同名 `.sha256`。上板前本机核一次，机上再核一次。

## 2.1 维护约定（2026-11-10 起由本 agent 负责本目录）

**我负责的：**

- 编译入口只有 `build.ps1`（`build.bat` 仅转发），不让第二套参数存在。
- 每个新产物：带日期名 + 同名 `.sha256` + 在本文件第 4 节登记。
- 上板流程固定：本地核 md5 → scp 到 `/mnt/UDISK/` → 机上 `md5sum` 核对 → `cp -p` 备份旧版 → 替换 → 再核一次。
- 源码改动前先说明“要改哪个文件、改什么、预期现象”，等你确认再动 `main.go` / `oled_bootanim.go` / `kvm_hid.go` 这些核心文件。
- 出问题先取证（日志、ps、时间线）再改代码，不靠猜。

**我不动的：**

- 不删你手写的脚本与资料（`install-*.py`、`make-update-package.py`、`OTA-UPDATE.md`、`mqtt.example.json` 等）。
- 不覆盖板上的二进制而不留备份。
- 旧产物不直接删；默认移到本目录下 `_archive/` 保留，除非你明确说删。

**待你定的（未处理）：**

- 根目录 12 个二进制（≈181MB，含 `-new`、`.prev`、`nd-v26bx` 等历史版本）与 2 个 `.gz`（16MB）是否归档。
- 子目录 `device6-current-update-20261108`（103 文件 / 107MB，一次 OTA 更新包）、`debug-image-1108`（25MB 镜像）、`reakbackfrom-no1`（14MB 旧二进制副本）、`temp`（123KB）是否归档。

## 3. 现存产物清单（2026-11-10 盘点）

| 文件 | 体积 | mtime | md5 | 归属判定 |
|---|---|---|---|---|
`nd-v26bx-smb-kvm-test-new` | 15,646,932 | 11/9 16:27:32 | `a530fbafdbc7d656c078e0521a4beda8` | **板上正在跑的版本**（与机上逐字节一致，sha256 `c8e11bb9…e85fe8`）。本 agent 编（11/9 16:27），并于板端 21:32 部署 —— 这是本 agent 最后一次上板的那一份 |
`nd-v26bx-mqtt` | 15,577,373 | 11/9 14:52:15 | `bba812aa63ba885ab1a6feef9953a0b4` | 本 agent 编（“先 ready 再动画”版），装机后成为板端 `.bak-boot3` |
`nd-v26bx-smb-kvm-test` | 15,571,212 | 11/9 13:45:28 | `c56c8a49c167a199cf2169b9a52db1eb` | 交接前 Codex 侧（手工 `-o` 命名，与 `build-smb-test.ps1` 的输出名不同） |
`nd-v26bx-smb-test` | 15,401,780 | 11/8 02:54:07 | `1cb199178e93236e341a4ad458032cf2` | Codex 侧（`build-smb-test.ps1` 产物） |
`nd-v26bx` | 14,040,212 | 10/31 21:16:41 | `6337c410cd43a31524558238e559a004` | Codex 侧（`build.bat` 未写 `-o`，默认取 module 名） |
`nd-v26bx-oled-network` | 14,694,049 | 11/7 18:32:45 | `432388e1a844014b78f86427ca0ca01a` | 历史 |
`nd-v26bx-mqtt-level-trigger` | 14,683,785 | 11/5 23:06:57 | `6794cd313a4fb591cb3986c88c63e047` | 历史 |
`nd-v26bx-mqtt-single-camera` | 14,683,184 | 11/5 17:33:00 | `3b8b6763be280f7fbf01d7dfb558f431` | 历史 |
`nd-v26bx-mqtt-udisk-logs` | 14,677,483 | 11/5 14:44:53 | `14fdd9e00b0466bc2e20b1ceeff64dfb` | 历史 |
`nd-v26bx-mqtt-motion-audio` | 14,676,230 | 11/4 21:05:14 | `ad13eca254a397888c0a408fb12a1172` | 历史 |
`nd-v26bx-smb-kvm-test-new.prev` | 15,577,373 | 11/9 15:25:23 | `bba812aa63ba885ab1a6feef9953a0b4` | 与 `nd-v26bx-mqtt` 同一份文件的副本 |

板端对应备份（`/usr/bin/`，2026-11-11 实测）：`.bak-boot3` 15,577,373 md5 `bba812aa…`、`.bak-boot4` 15,646,678 md5 `c02699aa…`、`.bak-boot5` 15,647,784 md5 `29772ca1…`、`.bak6` 15,549,993 md5 `efae8c9b…`（本 agent 编的按钮初始化修复版）、`.bak-boot2` 15,578,082、`.bak-ai` 15,577,773、`.bak7` 15,578,433、`nd-v26bx` 15,401,780、`nd-mt` 3,840,246。

## 3.1 可复现性验证（2026-11-10，接管当天）

用本目录 `build.ps1` 从当前源码树重编一次，得到 `nd-v26bx-handoff-20261110`：

```
size   15646932
md5    a530fbafdbc7d656c078e0521a4beda8
sha256 c8e11bb935d4af4318369ff396fd952781049f57c1de73bc031043a625e85fe8
srcfp  a9a6ff74fbe32fabefc3d97feec37e3cf3820ed6877415f64773565952eec650
```

与板上 `/usr/bin/nd-v26bx-smb-kvm-test` **逐字节一致**。结论：

1. 板上跑的程序就是这份源码树编出来的，**源码与二进制一一对应**，以后不必再靠体积 / mtime 猜身份。
2. 该二进制由本 agent 于 11/9 16:27 编译、板端 21:32 部署，是最后一次上板的那一份。此前的部署顺序（同一本地文件名 `-new`，只有 md5 不同）：21:08 `2c65ee10…` 15,645,052 → 21:18 `c02699aa…` 15,646,678（现 `.bak-boot4`）→ 21:20 `29772ca1…` 15,647,784（现 `.bak-boot5`）→ 21:32 `a530fbaf…` 15,646,932（当前在跑）。

**教训**：四次部署都叫 `nd-v26bx-smb-kvm-test-new`，事后只能靠 md5 区分，这正是 §2 命名规则与 §4 登记表要解决的问题。

`srcfp` 是判断“源码有没有动过”的唯一凭据：下次 `srcfp` 没变 = 源码没改；变了 = 有人改过源码，先看 git 不可用时的文件 mtime。

## 4. 构建登记（`build.ps1` 自动追加，勿手工重排）

| 时间 | 产物 | 体积 | md5 | sha256 | srcfp |
|---|---|---|---|---|---|
| 2026-11-10 21:35 | `nd-v26bx-handoff-20261110` | 15646932 | `a530fbafdbc7d656c078e0521a4beda8` | `c8e11bb935d4af4318369ff396fd952781049f57c1de73bc031043a625e85fe8` | `a9a6ff74fbe32fabefc3d97feec37e3cf3820ed6877415f64773565952eec650` |
| 2026-11-10 21:36 | `nd-v26bx-handoff-20261110` | 15646932 | `a530fbafdbc7d656c078e0521a4beda8` | `c8e11bb935d4af4318369ff396fd952781049f57c1de73bc031043a625e85fe8` | `a9a6ff74fbe32fabefc3d97feec37e3cf3820ed6877415f64773565952eec650` |
| 2026-11-10 21:45 | `nd-v26bx-20261110-2145`（验证用，已删除） | 15646932 | `a530fbafdbc7d656c078e0521a4beda8` | `c8e11bb935d4af4318369ff396fd952781049f57c1de73bc031043a625e85fe8` | `a9a6ff74fbe32fabefc3d97feec37e3cf3820ed6877415f64773565952eec650` |
| 2026-11-18 12:48 | `nd-v26bx-videorec-20261118` | 15647452 | `62c290b0fd0bf758b2efc1b29b74d007` | `e9e31ea6aba174cdb162c818a86954b0103bd9dac2794dd694b6df620b362c57` | `29761f85241d4934793143487e0c2db810b0bdd506196e236f5ecb7dd0d1b938` |
| 2026-11-18 14:22 | `nd-v26bx-videorec2-20261118` | 15648193 | `775f4dafd17b71f29189611779e561f4` | `1a283f18db2bdb7c3d378c73ec91f8e9c7db2b11921d1b85b58cc5886e112ad9` | `715ca8381140958ff03c55c2a9507e02e86fda4dae4a3c162c497b36d2f840ba` |
| 2026-11-18 21:09 | `nd-v26bx-videorec3-20261119` | 15648193 | `7594df68304275c7c6f21c004d553f56` | `d451fbe26870e8c90f4d3d0357fa4053ef7d12a06a1eb63fe3c8f10e9e1065d6` | `715ca8381140958ff03c55c2a9507e02e86fda4dae4a3c162c497b36d2f840ba` |
| 2026-11-19 02:00 | `nd-v26bx-mipi-tdl-20261119` | 15579096 | `ea90da9f22116158a1e6800f8d293c95` | `bdba189f1343bb95397af499ae0ba9c896dedd0e3a232eaf1bb08bc0f3e00620` | `e1348a4162b2bb60eb207a7ff0ab2ee132e61168763f65bfc931e21f9b0ba56d` |
| 2026-11-19 09:05 | `nd-v26bx-videomutex-20261119` | 15645185 | `c302a152afd268269eb54dbfe5b5e6a6` | `b808681f5774d472349054cd1c6c0510d15bc9457627b3413a729763df3ad84a` | `fa0f11f642ca29563b771be72d046fd63a654a1f4f4d7bf8373ba8e2f585b1a3` |
| 2026-11-19 23:59 | `nd-v26bx-videodecouple-20261119` | 15645578 | `b6170a4ad295cd04440814dbb74eaa00` | `4ba02e9c53ca5abfa5b7f1a452edcfa824b0dbcdebb4f466664990df33f869e9` | `5645aa1d93073747bc4936150e9e123bdd1aa13424a4487064edebaacd30aab1` |
| 2026-11-24 11:19 | `nd-v26bx-netvoice-20261124` | 15645598 | `b490257c533c1aa74f55cec3901e64b6` | `f1abf6fab0f597fec90846c2c7d19d420aee4f5e662552cfdecd4a95e7ebe274` | `76b0952a2d1693958e8d52f99a766443a062f8ecda2634b59734abd919c7b6cf` |
| 2026-11-25 22:28 | `nd-v26bx-nooled-20261125` | 15651618 | `829ca5423183675e9cc2b7968db96faa` | `b0fcdc7a50e1114ddd139d55d9f610eb49e07ced9986190f841d20d00348c5d5` | `04c2fe2eec49137c9846abb84d5f2ad2b3f870abf2a5cdc27980b32a294d0fcb` |
| 2026-12-08 15:59 | `nd-v26bx-setmotion-20261208` | 15653435 | `84b6973a0825abec7ce1c0630dee1d95` | `6baaddeaa2d6c0aea9dbf5d523e5c460e43e365e384a04669b5d3381e1297e50` | `5fcfcd7804a647a4ac9492a52449dcb2247bd4705dd9fa9aba84de332ea7bd1b` |
| 2026-12-08 20:47 | `nd-v26bx-videotransport-20261208` | 15652141 | `9dc4228362cd421611ae7fb81a550992` | `8690e17ef106aae35958e220a7a8a3c74ea7580ff9fa573484f978c9280489d7` | `54d6810a50c367d693923f7b345e3797f0cea488665f6f708c60063929a48ec9` |
| 2026-12-14 18:05 | `nd-v26bx-muse-20261214-21` | 16442215 | `504671e6f69e2673085be1ee46c5e31a` | `459fe1d7416f8008a3b2e487daabdc6102697c7947d7d323c7edf01f39a346c2` | `1bc43e786f3a595cececf11046c95ac485635e19278db53800ec1ae9a42aeb45` |
