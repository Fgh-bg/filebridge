# FileBridge

[![下载最新版](https://img.shields.io/github/v/release/Fgh-bg/filebridge?style=for-the-badge&label=%E4%B8%8B%E8%BD%BD)](https://github.com/Fgh-bg/filebridge/releases/latest)


手机 ⇄ 电脑，隔空丢文件。

**电脑上双击一个程序，手机上用浏览器打开它给的地址，就能互传**——图片、视频、文档、压缩包，拖过去就行，不压缩、不转码、不用账号、不走云端。

```
电脑                               手机
┌─────────────┐    同一 Wi-Fi    ┌────────────┐
│ FileBridge  │ ◄──────────────► │ 浏览器打开 │
│  data/      │   拖拽 / 点选     │  就能传    │
└─────────────┘                  └────────────┘
```

---

## 用哪个版本

| 版本 | 适合 | 电脑上要装什么 |
|---|---|---|
| **单文件版**（`dist/` 里的） | 任何电脑，不想折腾 | **什么都不用装**，双击就行 |
| **Python 版**（本仓库根目录） | 已经有 Python 的电脑 | Python 3.8+ |

### 下载哪个文件

到仓库的 **Releases** 页下载（`FileBridge-x.y.z-all.zip` 里是全平台 + 启动脚本；也可以只下自己那个平台的文件）。

看你的电脑：

| 电脑 | 文件 |
|---|---|
| Mac（M 系列，2020 年后） | `filebridge-macos-arm64` |
| Mac（Intel） | `filebridge-macos-intel` |
| Windows（64 位，绝大多数） | `filebridge-windows-x64.exe` |
| Windows（ARM 平板 / 骁龙本） | `filebridge-windows-arm64.exe` |
| Linux x64 | `filebridge-linux-x64` |
| Linux ARM64（树莓派等） | `filebridge-linux-arm64` |

> 不知道怎么选：Windows 选 `x64.exe`，Mac 点「关于本机」看芯片。

---

## 怎么用

1. 把对应的文件放到电脑上任意文件夹（比如桌面）
2. **双击它**
3. 浏览器自动打开 `http://127.0.0.1:8899/`
4. 手机连**同一个 Wi-Fi**，浏览器输入窗口里显示的那个地址，比如 `http://MacBook-Pro.local:8899`

第一次打开会让你输 **PIN**（6 位数字），就在运行程序的那个窗口里，长这样：

```
    访问 PIN   482913
```

输一次就行，之后同一台设备记 30 天，不用天天输。

搞定。之后：

- **电脑 → 手机**：电脑上拖文件进网页，手机上刷新就能看到、下载
- **手机 → 电脑**：手机上点「选择文件」或「拍照 / 录像」，传上去，电脑端自动出现
- 文件落在程序旁边的 `data/` 里；从桌面图标（.app）启动时，落在 `~/FileBridge/`

### PIN 是干嘛的

防止同一网络里的陌生人翻你的文件。没有 PIN，谁扫到端口都能看、能删。

- **想自己定**：`./filebridge-macos-arm64 -pin 123456`
- **忘了**：看 `data/.pin` 文件，或者删掉它重启程序会随机生成新的
- **不想要**：加 `-pin off` 关掉认证（不建议在公共网络这么干）

### 记不住地址？

点网页右上角 🔗，里面有地址和 IP 兜底，点一下就复制。

### 手机上像个 App

手机浏览器打开后，点「分享 → 添加到主屏幕」，以后点图标直接进。

---

## 打不开怎么办

| 现象 | 原因 | 怎么办 |
|---|---|---|
| `.local` 地址打不开 | 部分安卓 / 访客网络屏蔽 mDNS | 用 🔗 里那个 `192.168.x.x` 的 IP |
| 手机连不上 | 不在同一个 Wi-Fi | 两个设备连同一个路由器（别连访客网络） |
| Windows 弹「已保护你的电脑」 | SmartScreen 没签名 | 点「更多信息 → 仍要运行」 |
| Mac 提示「无法打开」 | Gatekeeper 没签名 | 右键 → 打开 → 打开 |
| 端口被占用 | 已经开着一个 | 换端口：`./filebridge-macos-arm64 -port 8900` |
| 传大视频断了 | 网络抖动 | 程序支持断点续传，重传会自动接着来 |

---

## 单文件版自带什么

- 网页界面（深色、手机适配、拖拽、预览、下载）
- 分片上传 + 断点续传（大文件友好）
- Range 请求（视频可以边下边播）
- 中文文件名、重名自动改名
- 局域网地址自动探测（会过滤 Parallels / Docker 等虚拟网卡）
- PWA（可加到主屏幕）

## 命令行参数

```
-port       端口，默认 8899
-data       文件存放目录，默认是程序旁边的 data/
-pin        访问 PIN；不填就自动生成并存进 data/.pin；填 off 关闭认证
-open       启动后自动开浏览器，默认 true；服务器/无界面环境设 false
-autostart  开机自启管理：install 装 / remove 卸 / status 看状态 / dump 只打印要写什么
-shortcut   桌面快捷方式：create 建 / remove 删 / status 看 / dump 只打印要写什么
```

---

## 桌面快捷方式（可选）

想让程序**出现在桌面/启动台**，双击就能开，不用去翻文件夹：

**macOS**：双击 `创建桌面快捷方式.command`。它会生成一个真正的 `FileBridge.app`
（放在 `~/Applications`），桌面再放一个别名。之后可以把它拖进 Dock、丢进启动台，
或者直接用聚焦（⌘ + 空格）搜 FileBridge。

**Windows**：在程序目录开 PowerShell / CMD，跑：

```bat
filebridge-windows-x64.exe -shortcut=create
```

桌面就会出现 `FileBridge.lnk`，双击即可。也可以右键固定到任务栏/开始菜单。

**Linux**：

```bash
./filebridge-linux-x64 -shortcut=create
```

会写 `~/Desktop/FileBridge.desktop` 和 `~/.local/share/applications/filebridge.desktop`
（后者会让它出现在应用菜单里）。

删除：把 `create` 换成 `remove`。查状态：`status`。

> 快捷方式双击时如果程序已经在跑（比如装了开机自启），它不会报"端口被占用"，
> 而是直接帮你把页面打开——多开也不会打架。

## 开机自启（可选）

程序自带，不需要另装脚本、不改系统设置。装上之后开机就在后台跑，手机上随时能用。

**Mac**：双击 `安装开机自启.command`；撤掉就双击 `关闭开机自启.command`。

**Windows**：在 exe 所在文件夹打开 cmd：

```
filebridge-windows-x64.exe -autostart=install
filebridge-windows-x64.exe -autostart=remove
```

**Linux**：

```
./filebridge-linux-x64 -autostart=install
./filebridge-linux-x64 -autostart=remove
```

看有没有装：

```
filebridge-macos-arm64 -autostart=status
```

原理和落点：

| 系统 | 写什么 | 在哪 |
|---|---|---|
| macOS | LaunchAgent plist | `~/Library/LaunchAgents/com.filebridge.local.plist` |
| Windows | 注册表 Run 键 | `HKCU\Software\Microsoft\Windows\CurrentVersion\Run` |
| Linux | XDG autostart | `~/.config/autostart/filebridge.desktop` |

都是**当前用户级别**，不要管理员密码，卸载就是删掉那一项，不留残渣。

自启启动时**不会弹浏览器**，要用的时候直接打开地址就行。

---

## Python 版

电脑里有 Python 3.8+ 的话，不用下载可执行文件：

```bash
cd filebridge
./start.command          # Mac：双击也行
# 或
python3 server.py
```

手机端体验完全一样。想开机自启（macOS）：

```bash
./autostart.command
```

会创建一个 LaunchAgent，登录后自动在后台跑。

---

## 自己编译（单文件版）

需要 Go 1.25+：

```bash
cd go
./build.sh
```

产物在 `dist/`，六个平台一次出齐。

如果想在这台机器上重复编译而不想每次重下工具链，可以把它放在 `filebridge/.toolchain/go`，`build.sh` 会优先用它。

---

## 结构

```
filebridge/
├── server.py              Python 版后端（零依赖）
├── static/index.html      网页（两个版本共用）
├── start.command          Mac 一键启动（Python 版）
├── autostart.command      Mac 开机自启（Python 版）
├── go/
│   ├── main.go            单文件版后端（Go）
│   └── build.sh           六平台交叉编译
├── dist/                  编译好的可执行文件
└── data/                  传过来的文件都在这
    └── .uploading/        上传中的临时分片（可忽略）
```
