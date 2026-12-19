# zu-ui（sing-box 单机面板）

单机 Web 控制面板，面板与 sing-box 核心在同一台服务器，核心由面板自己拉起管理。

支持：Debian/Ubuntu（systemd）、Alpine（OpenRC）；amd64、arm64；纯 IPv4、纯 IPv6、双栈。

## 一键安装

在服务器上（root）运行这一条命令，脚本会自己下载面板包并弹出数字菜单：

```sh
curl -fsSL https://raw.githubusercontent.com/Forlorn-zulpo/zu-ui/main/install.sh | sh
```

选 `1` 固定安装（端口 `8843`，账号 `zulpo`，路径 `/zulpo`），或选 `2` 手动安装（填写端口/账号/密码/路径，直接回车用默认值）。

安装完成访问：`http://服务器IP:8843/zulpo`（纯 IPv6 用 `http://[IPv6地址]:8843/zulpo`）。

> 装完请立即修改默认密码（菜单 `6`），账号用菜单 `5` 修改。同时确保云厂商安全组/防火墙放行面板端口（默认 `8843/tcp`），节点端口也需自行放行。

## 本地包安装

也可以把面板包上传到服务器，解压后运行安装脚本：

```sh
tar -xzf zu-ui-1.0.4.tar.gz
cd zu-ui-1.0.4
sh install.sh
```

## 管理菜单

安装后在服务器输入 `zu-ui` 弹出数字菜单（`zu` 为兼容别名）（也可以重新运行一键命令或 `sh install.sh`）：

| 数字 | 功能 |
|---|---|
| 1 | 安装（固定：8843 + 账号 zulpo + /zulpo） |
| 2 | 安装（手动：填端口/账号/密码/路径） |
| 3 | 重启面板 |
| 4 | 修改面板端口 |
| 5 | 修改账号 |
| 6 | 修改密码 |
| 7 | 修改路径 |
| 8 | 卸载（保留数据） |
| 9 | 完全卸载 |
| 0 | 退出 |

菜单立即显示选项，随后显示面板运行状态（运行中/未运行）、核心运行状态与 sing-box 版本、访问地址和账号；状态探测限时约 2 秒，慢网络也不会长时间空白。安装完成只显示访问地址和账号，不显示密码。

## sing-box 核心下载

安装时自动从官方 GitHub（SagerNet/sing-box）拉取**最新稳定版**，不拉 alpha/beta/prerelease。下载依次尝试：`curl` 默认 → `curl -6` → GitHub 镜像兜底。

纯 IPv6 机器上 GitHub 官方通常没有 IPv6 地址，主要靠镜像兜底。镜像可配：脚本顶部 `GITHUB_MIRROR` 变量，或运行时传入：

```sh
GITHUB_MIRROR="https://你的镜像" sh install.sh
```

镜像是第三方服务、可能失效，失效时换一个可用的即可；`GITHUB_MIRROR=""` 表示禁用镜像。官方、IPv6、镜像全部失败时脚本明确报错退出，不会拿旧版凑数、不会假装成功。

## 文件位置

- 面板程序：`/usr/local/bin/zu-ui-panel`
- sing-box 核心：`/usr/local/bin/sing-box`
- 管理命令：`/usr/local/bin/zu-ui`（`zu` 为兼容别名）
- 数据目录：`/etc/zu-ui`（`data.json`、sing-box 配置、证书、日志）
- 服务：systemd `zu-ui.service` / OpenRC `/etc/init.d/zu-ui`

面板设置（端口/账号/密码/路径）首次安装时写入 `data.json`，之后以 `data.json` 为准，用菜单 4–7 修改。

## 卸载

- 菜单 `8` 保留数据卸载：删除面板程序、服务和管理命令 `zu-ui` 与 `zu`，保留 `/etc/zu-ui` 数据和 sing-box 核心；重新运行安装即可恢复原有设置与节点。
- 菜单 `9` 完全卸载：面板程序、服务、`zu-ui` 与 `zu`、sing-box 核心和全部数据全删，需二次确认输入 `yes`，不可恢复。

## 本地测试（开发用）

`ZULPO_TEST_ROOT=/tmp/zu-ui-test ZULPO_SKIP_CORE=1 sh install.sh` 可把安装路径前缀到临时目录测菜单逻辑，不调用 systemctl/rc-service、不往本机 `/usr/local` 装东西；`ZULPO_INIT_SYSTEM=openrc` 可测 OpenRC 服务文件。
