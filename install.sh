#!/bin/sh
# zu-ui（sing-box 单机面板）安装 / 管理脚本
#
# 用法：
#   sh install.sh          显示数字菜单（主要方式）
#   zu-ui                  安装完成后，服务器上输入 zu-ui 显示同一菜单
#                          （zu 为兼容别名）
#   sh install.sh install-fixed / install-manual / restart /
#                 uninstall-keep / uninstall-full
#                          可选子命令（与菜单 1/2/3/8/9 相同）
#
# 支持：Debian/Ubuntu（systemd）、Alpine（OpenRC）；amd64、arm64；
#       纯 IPv4、纯 IPv6、双栈。
#
# 面板二进制：与本脚本同目录的 zu-ui-panel-linux-amd64 /
#             zu-ui-panel-linux-arm64（本地包优先）。
#             管理命令 /usr/local/bin/zu-ui 是本脚本，
#             面板程序是 /usr/local/bin/zu-ui-panel，不重名。
# 核心 sing-box：安装时从官方 GitHub 拉取最新 stable（不拉
#             alpha/beta/prerelease），面板程序自己拉起管理核心，
#             本脚本不单独建核心服务。
#
# 可配变量（改下面默认值，或用环境变量传入）：
#
#   DOWNLOAD_URL  面板包远程下载地址（.tar.gz，包内含
#                 zu-ui-panel-linux-amd64、zu-ui-panel-linux-arm64、
#                 install.sh）。
#                 本地包同目录已有二进制时不用它。一键安装：
#                 curl -fsSL https://raw.githubusercontent.com/Forlorn-zulpo/zu-ui/main/install.sh | sh
#                 脚本会自己下载面板包，菜单输入从终端读取。
#
#   GITHUB_MIRROR GitHub 镜像兜底（空格分隔多个，格式为
#                 “镜像前缀/原始URL”，如
#                 https://ghproxy.net/https://github.com/...）。
#                 下载顺序：curl 默认 -> curl -6 -> 镜像兜底。
#                 纯 IPv6 机器上 GitHub 官方通常没有 IPv6 地址，
#                 主要靠镜像兜底；镜像是第三方服务、可能失效，
#                 失效时换一个可用的：GITHUB_MIRROR="https://你的镜像" sh install.sh
#                 设为空（GITHUB_MIRROR=""）表示禁用镜像。
#                 官方、IPv6、镜像全部失败时明确报错退出，
#                 不会拿旧版凑数、不会假装成功。
#
# 测试用环境变量（正式安装不要设）：
#   ZULPO_TEST_ROOT   安装路径前缀到临时目录（如 /tmp/zulpo-test），
#                     且不调用 systemctl/rc-service/防火墙、不探公网 IP。
#   ZULPO_INIT_SYSTEM systemd 或 openrc（配合 ZULPO_TEST_ROOT 测两种服务文件）。
#   ZULPO_ARCH        amd64 或 arm64（覆盖架构探测）。
#   ZULPO_CORE_BIN    本地 sing-box 二进制路径（离线/测试时跳过下载）。
#   ZULPO_SKIP_CORE   仅 ZULPO_TEST_ROOT 下有效：跳过核心下载（测菜单逻辑）。
#   ZULPO_PUBLIC_IP   覆盖访问地址里显示的 IP。

DOWNLOAD_URL="${DOWNLOAD_URL:-https://github.com/Forlorn-zulpo/zu-ui/raw/main/dist/zu-ui-1.0.4.tar.gz}"
GITHUB_MIRROR="${GITHUB_MIRROR-https://ghproxy.net https://mirror.ghproxy.com https://gh-proxy.com}"

SING_BOX_API="https://api.github.com/repos/SagerNet/sing-box/releases/latest"
SING_BOX_LATEST_PAGE="https://github.com/SagerNet/sing-box/releases/latest"
SING_BOX_DOWNLOAD_BASE="https://github.com/SagerNet/sing-box/releases/download"

# ---- 路径（ZULPO_TEST_ROOT 为空时即正式路径）----
ROOT="${ZULPO_TEST_ROOT:-}"
case "$ROOT" in
    */) ROOT="${ROOT%/}" ;;
esac
BIN_DIR="$ROOT/usr/local/bin"
PANEL_BIN="$BIN_DIR/zu-ui-panel"
CORE_BIN="$BIN_DIR/sing-box"
ZU_BIN="$BIN_DIR/zu-ui"
ZU_ALIAS="$BIN_DIR/zu"
DATA_DIR="$ROOT/etc/zu-ui"
DATA_JSON="$DATA_DIR/data.json"
SYSTEMD_UNIT="$ROOT/etc/systemd/system/zu-ui.service"
OPENRC_INIT="$ROOT/etc/init.d/zu-ui"
PIDFILE="$ROOT/run/zu-ui.pid"

# ---- 本脚本自身位置（装 zu / 找本地包用）----
case "$0" in
    */*) _self_path="$0" ;;
    *)   _self_path="$(command -v "$0" 2>/dev/null || printf '%s' "$0")" ;;
esac
SCRIPT_DIR="$(CDPATH= cd "$(dirname "$_self_path")" 2>/dev/null && pwd)"
[ -n "$SCRIPT_DIR" ] || SCRIPT_DIR="$(pwd)"
case "$_self_path" in
    /*) SCRIPT_PATH="$_self_path" ;;
    *)  SCRIPT_PATH="$SCRIPT_DIR/$(basename "$_self_path")" ;;
esac

STAGE_DIR=""
IP_CHECKED=""
PUBLIC_IP_DISPLAY=""
CUR_PORT=""
CUR_PATH=""
CUR_USER=""

cleanup_stage() {
    if [ -n "$STAGE_DIR" ] && [ -d "$STAGE_DIR" ]; then
        rm -rf "$STAGE_DIR"
    fi
    STAGE_DIR=""
}
trap cleanup_stage EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

msg()  { printf '%s\n' "$*"; }
warn() { printf '警告：%s\n' "$*" >&2; }
err()  { printf '错误：%s\n' "$*" >&2; }
die()  { err "$*"; exit 1; }

is_test() { [ -n "$ROOT" ]; }

require_root() {
    if is_test; then
        return 0
    fi
    if [ "$(id -u 2>/dev/null)" != "0" ]; then
        err "需要 root 权限运行（请用 root 登录或 sudo -i 后重试）。"
        return 1
    fi
    return 0
}

# ---- 架构 / init 系统探测 ----
detect_arch() {
    if [ -n "${ZULPO_ARCH:-}" ]; then
        ARCH="$ZULPO_ARCH"
    else
        case "$(uname -m 2>/dev/null)" in
            x86_64|amd64)   ARCH="amd64" ;;
            aarch64|arm64)  ARCH="arm64" ;;
            *) die "不支持的 CPU 架构：$(uname -m 2>/dev/null)（仅支持 amd64、arm64）。" ;;
        esac
    fi
    case "$ARCH" in
        amd64|arm64) ;;
        *) die "不支持的架构：$ARCH（仅支持 amd64、arm64）。" ;;
    esac
}

detect_init() {
    if [ -n "${ZULPO_INIT_SYSTEM:-}" ]; then
        INIT_SYSTEM="$ZULPO_INIT_SYSTEM"
    elif is_test; then
        INIT_SYSTEM="systemd"
    elif [ -f /etc/alpine-release ] || command -v rc-service >/dev/null 2>&1; then
        INIT_SYSTEM="openrc"
    elif command -v systemctl >/dev/null 2>&1; then
        INIT_SYSTEM="systemd"
    else
        INIT_SYSTEM="none"
    fi
    case "$INIT_SYSTEM" in
        systemd|openrc) ;;
        *) die "未检测到 systemd 或 OpenRC，本脚本仅支持 Debian/Ubuntu（systemd）与 Alpine（OpenRC）。" ;;
    esac
}

# ---- 依赖：curl、tar、CA 证书 ----
ensure_tools() {
    _et_need=""
    command -v curl >/dev/null 2>&1 || _et_need="$_et_need curl"
    command -v tar  >/dev/null 2>&1 || _et_need="$_et_need tar"
    if [ -z "$_et_need" ]; then
        return 0
    fi
    if is_test; then
        die "缺少工具：$_et_need（测试模式不自动安装）。"
    fi
    msg "缺少工具：$_et_need，尝试自动安装..."
    if command -v apk >/dev/null 2>&1; then
        apk add --no-cache curl ca-certificates tar || die "apk 安装依赖失败，请手动安装 curl、ca-certificates、tar 后重试。"
    elif command -v apt-get >/dev/null 2>&1; then
        apt-get update && apt-get install -y curl ca-certificates tar || die "apt 安装依赖失败，请手动安装 curl、ca-certificates、tar 后重试。"
    else
        die "缺少工具：$_et_need，且未找到 apk/apt-get，请手动安装后重试。"
    fi
    command -v curl >/dev/null 2>&1 || die "curl 仍不可用，无法继续。"
    command -v tar  >/dev/null 2>&1 || die "tar 仍不可用，无法继续。"
}

# ---- 下载：curl 默认 -> curl -6 -> GitHub 镜像兜底 ----
# curl_try <ip标志(""或-6)> <URL> <目标文件> <超时秒>
curl_try() {
    rm -f "$3"
    if [ -n "$1" ]; then
        if [ -t 1 ]; then
            curl -6 -fL --progress-bar --connect-timeout 15 --max-time "$4" -A "zu-ui-installer" -o "$3" "$2"
        else
            curl -6 -fsSL --connect-timeout 15 --max-time "$4" -A "zu-ui-installer" -o "$3" "$2"
        fi
    else
        if [ -t 1 ]; then
            curl -fL --progress-bar --connect-timeout 15 --max-time "$4" -A "zu-ui-installer" -o "$3" "$2"
        else
            curl -fsSL --connect-timeout 15 --max-time "$4" -A "zu-ui-installer" -o "$3" "$2"
        fi
    fi
    _ct_rc=$?
    if [ "$_ct_rc" -ne 0 ]; then
        rm -f "$3"
        return 1
    fi
    [ -s "$3" ]
}

# fetch_file <URL> <目标文件> <超时秒>
fetch_file() {
    _ff_url="$1"
    _ff_dest="$2"
    _ff_timeout="$3"
    msg "下载：$_ff_url"
    if curl_try "" "$_ff_url" "$_ff_dest" "$_ff_timeout"; then
        return 0
    fi
    warn "默认方式下载失败，尝试 IPv6（curl -6）..."
    if curl_try "-6" "$_ff_url" "$_ff_dest" "$_ff_timeout"; then
        return 0
    fi
    case "$_ff_url" in
        *github.com*|*api.github.com*) ;;
        *)
            err "下载失败：$_ff_url（默认与 IPv6 均失败）。"
            return 1
            ;;
    esac
    if [ -z "$GITHUB_MIRROR" ]; then
        err "下载失败：$_ff_url（官方与 IPv6 均失败，且 GITHUB_MIRROR 已禁用）。"
        return 1
    fi
    # shellcheck disable=SC2086
    set -- $GITHUB_MIRROR
    for _ff_mirror in "$@"; do
        _ff_murl="${_ff_mirror%/}/$_ff_url"
        warn "尝试 GitHub 镜像兜底：$_ff_murl"
        if curl_try "" "$_ff_murl" "$_ff_dest" "$_ff_timeout"; then
            return 0
        fi
        if curl_try "-6" "$_ff_murl" "$_ff_dest" "$_ff_timeout"; then
            return 0
        fi
    done
    err "下载失败：$_ff_url（官方、IPv6、镜像兜底全部失败）。"
    return 1
}

# ---- sing-box 最新 stable ----
valid_stable_tag() {
    case "$1" in
        *alpha*|*beta*|*-rc*|*pre*|*dev*) return 1 ;;
        v[0-9]*.[0-9]*.[0-9]*) return 0 ;;
        *) return 1 ;;
    esac
}

# 镜像兜底时 api.github.com 未必能经镜像访问，再用 releases/latest
# 的跳转地址确认最新 stable 的 tag。
tag_from_latest_redirect() {
    _tr_url="$1"
    _tr_ipflag="$2"
    if [ -n "$_tr_ipflag" ]; then
        _tr_headers="$(curl -6 -sI --connect-timeout 10 --max-time 20 -A "zu-ui-installer" "$_tr_url" 2>/dev/null)"
    else
        _tr_headers="$(curl -sI --connect-timeout 10 --max-time 20 -A "zu-ui-installer" "$_tr_url" 2>/dev/null)"
    fi
    printf '%s\n' "$_tr_headers" | tr -d '\r' \
        | sed -n 's|^[Ll]ocation:.*/releases/tag/\(v[^/[:space:]]*\).*|\1|p' \
        | head -n 1
}

get_latest_singbox_tag() {
    SING_BOX_TAG=""
    _gt_json="$STAGE_DIR/sing-box-release.json"
    if fetch_file "$SING_BOX_API" "$_gt_json" 30; then
        SING_BOX_TAG="$(sed -n 's/.*"tag_name"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' "$_gt_json" | head -n 1)"
        if valid_stable_tag "$SING_BOX_TAG"; then
            return 0
        fi
        warn "官方 API 返回的 tag 不是 stable：${SING_BOX_TAG:-（空）}，继续尝试其他方式确认最新 stable..."
        SING_BOX_TAG=""
    fi
    # 兜底：releases/latest 跳转（GitHub 的 latest 本身排除 prerelease）
    SING_BOX_TAG="$(tag_from_latest_redirect "$SING_BOX_LATEST_PAGE" "")"
    if valid_stable_tag "$SING_BOX_TAG"; then
        return 0
    fi
    SING_BOX_TAG="$(tag_from_latest_redirect "$SING_BOX_LATEST_PAGE" "-6")"
    if valid_stable_tag "$SING_BOX_TAG"; then
        return 0
    fi
    if [ -n "$GITHUB_MIRROR" ]; then
        # shellcheck disable=SC2086
        set -- $GITHUB_MIRROR
        for _gt_mirror in "$@"; do
            SING_BOX_TAG="$(tag_from_latest_redirect "${_gt_mirror%/}/$SING_BOX_LATEST_PAGE" "")"
            if valid_stable_tag "$SING_BOX_TAG"; then
                return 0
            fi
            SING_BOX_TAG="$(tag_from_latest_redirect "${_gt_mirror%/}/$SING_BOX_LATEST_PAGE" "-6")"
            if valid_stable_tag "$SING_BOX_TAG"; then
                return 0
            fi
        done
    fi
    SING_BOX_TAG=""
    return 1
}

# 下载并校验核心，结果放 CORE_SRC；任何失败直接退出，不装旧版凑数。
acquire_core() {
    CORE_SRC=""
    if [ "${ZULPO_SKIP_CORE:-}" = "1" ]; then
        if is_test; then
            warn "[测试模式] ZULPO_SKIP_CORE=1，跳过 sing-box 下载。"
            return 0
        fi
        die "ZULPO_SKIP_CORE 仅测试模式可用，正式安装必须拉取官方 sing-box 最新 stable。"
    fi
    if [ -n "${ZULPO_CORE_BIN:-}" ]; then
        [ -f "$ZULPO_CORE_BIN" ] || die "ZULPO_CORE_BIN 指向的文件不存在：$ZULPO_CORE_BIN"
        CORE_SRC="$STAGE_DIR/sing-box-bin"
        cp "$ZULPO_CORE_BIN" "$CORE_SRC" || die "复制本地 sing-box 失败。"
        chmod +x "$CORE_SRC"
        verify_core "$CORE_SRC"
        return 0
    fi
    msg "获取官方 sing-box 最新 stable 版本..."
    if ! get_latest_singbox_tag; then
        die "无法获取 sing-box 最新 stable（官方、IPv6、GitHub 镜像全部失败）。纯 IPv6 机器请检查 DNS，或换一个可用的镜像：GITHUB_MIRROR=\"https://你的镜像\" sh install.sh。本次未安装任何旧版核心，已退出。"
    fi
    _ac_ver="${SING_BOX_TAG#v}"
    _ac_tarball="sing-box-$_ac_ver-linux-$ARCH.tar.gz"
    _ac_url="$SING_BOX_DOWNLOAD_BASE/$SING_BOX_TAG/$_ac_tarball"
    msg "sing-box 最新 stable：$SING_BOX_TAG（$ARCH）"
    if ! fetch_file "$_ac_url" "$STAGE_DIR/$_ac_tarball" 300; then
        die "sing-box $SING_BOX_TAG 下载失败（官方、IPv6、镜像全部失败）。纯 IPv6 机器可换镜像重试：GITHUB_MIRROR=\"https://你的镜像\" sh install.sh。本次未安装任何旧版核心，已退出。"
    fi
    mkdir -p "$STAGE_DIR/core-extract"
    tar -xzf "$STAGE_DIR/$_ac_tarball" -C "$STAGE_DIR/core-extract" \
        || die "sing-box 压缩包解压失败（下载可能损坏），已退出。"
    if [ -f "$STAGE_DIR/core-extract/sing-box-$_ac_ver-linux-$ARCH/sing-box" ]; then
        CORE_SRC="$STAGE_DIR/core-extract/sing-box-$_ac_ver-linux-$ARCH/sing-box"
    else
        CORE_SRC="$(find "$STAGE_DIR/core-extract" -name sing-box -type f 2>/dev/null | head -n 1)"
    fi
    [ -n "$CORE_SRC" ] && [ -f "$CORE_SRC" ] || die "sing-box 压缩包里没找到 sing-box 程序，已退出。"
    chmod +x "$CORE_SRC"
    verify_core "$CORE_SRC"
}

verify_core() {
    if "$1" version > "$STAGE_DIR/core-version.txt" 2>&1; then
        msg "sing-box 校验可执行：$(head -n 1 "$STAGE_DIR/core-version.txt")"
    else
        die "sing-box 无法执行（架构不匹配或下载损坏），已退出，未假装成功。"
    fi
}

# ---- 面板二进制：本地包优先，否则 DOWNLOAD_URL ----
acquire_panel() {
    PANEL_SRC=""
    ZU_SRC=""
    for _ap_candidate in \
        "$SCRIPT_DIR/zu-ui-panel-linux-$ARCH" \
        "./zu-ui-panel-linux-$ARCH" \
        "$SCRIPT_DIR/dist/zu-ui-panel-linux-$ARCH" \
        "$SCRIPT_DIR/zu-ui-linux-$ARCH" \
        "./zu-ui-linux-$ARCH" \
        "$SCRIPT_DIR/dist/zu-ui-linux-$ARCH"
    do
        if [ -f "$_ap_candidate" ]; then
            PANEL_SRC="$STAGE_DIR/panel-bin"
            cp "$_ap_candidate" "$PANEL_SRC" || die "复制本地面板二进制失败：$_ap_candidate"
            msg "使用本地面板二进制：$_ap_candidate"
            break
        fi
    done
    if [ -z "$PANEL_SRC" ]; then
        if [ -z "$DOWNLOAD_URL" ]; then
            die "未找到本地面板二进制 zu-ui-panel-linux-$ARCH，且 DOWNLOAD_URL 未配置。请把 install.sh 与 zu-ui-panel-linux-$ARCH 放在同一目录再运行，或先填写脚本顶部 DOWNLOAD_URL。"
        fi
        msg "本地无面板二进制，从 DOWNLOAD_URL 下载面板包..."
        if ! fetch_file "$DOWNLOAD_URL" "$STAGE_DIR/panel.tar.gz" 300; then
            die "面板包下载失败：$DOWNLOAD_URL（已退出，未假装成功）。"
        fi
        mkdir -p "$STAGE_DIR/panel-extract"
        tar -xzf "$STAGE_DIR/panel.tar.gz" -C "$STAGE_DIR/panel-extract" \
            || die "面板包解压失败（DOWNLOAD_URL 须指向 .tar.gz），已退出。"
        _ap_found="$(find "$STAGE_DIR/panel-extract" -name "zu-ui-panel-linux-$ARCH" -type f 2>/dev/null | head -n 1)"
        if [ -z "$_ap_found" ]; then
            _ap_found="$(find "$STAGE_DIR/panel-extract" -name "zu-ui-linux-$ARCH" -type f 2>/dev/null | head -n 1)"
        fi
        [ -n "$_ap_found" ] && [ -f "$_ap_found" ] \
            || die "面板包里没找到 zu-ui-panel-linux-$ARCH，已退出。"
        PANEL_SRC="$STAGE_DIR/panel-bin"
        cp "$_ap_found" "$PANEL_SRC" || die "复制面板二进制失败。"
        _ap_script="$(find "$STAGE_DIR/panel-extract" -name install.sh -type f 2>/dev/null | head -n 1)"
        [ -n "$_ap_script" ] && ZU_SRC="$_ap_script"
    fi
    [ -s "$PANEL_SRC" ] || die "面板二进制为空，已退出。"
    chmod +x "$PANEL_SRC"
    # zu-ui 管理命令的来源：优先本脚本自身文件；curl | sh 管道运行时本脚本不是文件，
    # 用面板包里下载下来的 install.sh。
    if [ -f "$SCRIPT_PATH" ]; then
        ZU_SRC="$SCRIPT_PATH"
    fi
}

# ---- 文件安装（临时文件 + mv，覆盖运行中的程序也安全）----
install_file() {
    # install_file <源> <目标> <权限>
    mkdir -p "$(dirname "$2")" || return 1
    cp "$1" "$2.tmp.$$" || return 1
    chmod "$3" "$2.tmp.$$" || { rm -f "$2.tmp.$$"; return 1; }
    mv "$2.tmp.$$" "$2"
}

# ---- 服务文件 ----
# 首次安装（data.json 不存在）时服务启动参数带端口/账号/密码/路径，
# 面板首次启动据此初始化 data.json；之后以 data.json 为准，
# 参数仅首次生效。data.json 已存在（保留数据重装）时只写 -data。
# 首次启动成功且 data.json 生成后，再把服务改写为只带 -data，
# 避免旧密码长期留在服务文件里。
write_service() {
    # write_service <是否带初始化参数 1/0> <端口> <账号> <密码> <路径>
    if [ "$INIT_SYSTEM" = "systemd" ]; then
        mkdir -p "$(dirname "$SYSTEMD_UNIT")" || return 1
        _ws_pass="$(printf '%s' "$4" | sed 's/%/%%/g')"
        if [ "$1" = "1" ]; then
            _ws_exec="$PANEL_BIN -data $DATA_DIR -port $2 -username $3 -password $_ws_pass -path $5"
        else
            _ws_exec="$PANEL_BIN -data $DATA_DIR"
        fi
        cat > "$SYSTEMD_UNIT.tmp.$$" <<EOF
[Unit]
Description=zu-ui sing-box panel
After=network.target

[Service]
Type=simple
User=root
WorkingDirectory=$DATA_DIR
ExecStart=$_ws_exec
Restart=always
RestartSec=3
LimitNOFILE=1048576

[Install]
WantedBy=multi-user.target
EOF
        chmod 600 "$SYSTEMD_UNIT.tmp.$$"
        mv "$SYSTEMD_UNIT.tmp.$$" "$SYSTEMD_UNIT"
    else
        mkdir -p "$(dirname "$OPENRC_INIT")" || return 1
        if [ "$1" = "1" ]; then
            _ws_args="-data $DATA_DIR -port $2 -username $3 -password $4 -path $5"
        else
            _ws_args="-data $DATA_DIR"
        fi
        cat > "$OPENRC_INIT.tmp.$$" <<EOF
#!/sbin/openrc-run
name="zu-ui"
description="zu-ui sing-box panel"
command="$PANEL_BIN"
command_args="$_ws_args"
command_user="root"
supervisor="supervise-daemon"
respawn_delay=5
pidfile="$PIDFILE"
output_log="$DATA_DIR/service.log"
error_log="$DATA_DIR/service.log"

depend() {
    need net
}

start_pre() {
    checkpath --directory --mode 0700 "$DATA_DIR"
}
EOF
        chmod 700 "$OPENRC_INIT.tmp.$$"
        mv "$OPENRC_INIT.tmp.$$" "$OPENRC_INIT"
    fi
}

service_exists() {
    [ -f "$SYSTEMD_UNIT" ] || [ -f "$OPENRC_INIT" ]
}

service_enable_start() {
    if is_test; then
        msg "[测试模式] 跳过启用/启动服务（$INIT_SYSTEM）。"
        return 0
    fi
    if [ "$INIT_SYSTEM" = "systemd" ]; then
        systemctl daemon-reload || return 1
        systemctl enable zu-ui >/dev/null 2>&1 || warn "systemctl enable 失败，面板可能不会开机自启。"
        systemctl restart zu-ui || return 1
        sleep 1
        if systemctl is-active --quiet zu-ui; then
            return 0
        fi
        err "面板服务启动后未处于运行状态，请查看日志：journalctl -u zu-ui -n 50 --no-pager"
        return 1
    else
        rc-update add zu-ui default >/dev/null 2>&1 || warn "rc-update add 失败，面板可能不会开机自启。"
        rc-service zu-ui restart || return 1
        sleep 1
        if rc-service zu-ui status >/dev/null 2>&1; then
            return 0
        fi
        err "面板服务启动后未处于运行状态，请查看日志：$DATA_DIR/service.log"
        return 1
    fi
}

service_restart() {
    if is_test; then
        msg "[测试模式] 跳过重启服务（$INIT_SYSTEM）。"
        return 0
    fi
    if [ "$INIT_SYSTEM" = "systemd" ]; then
        systemctl restart zu-ui || return 1
        sleep 1
        systemctl is-active --quiet zu-ui
    else
        rc-service zu-ui restart || return 1
        sleep 1
        rc-service zu-ui status >/dev/null 2>&1
    fi
}

# 停止、禁用并删除服务文件（卸载用；两种服务文件都清掉防残留）
service_stop_remove() {
    if is_test; then
        msg "[测试模式] 跳过 systemctl/rc-service 停用，仅删除服务文件。"
    elif [ "$INIT_SYSTEM" = "systemd" ]; then
        systemctl disable --now zu-ui >/dev/null 2>&1 || true
    else
        rc-service zu-ui stop >/dev/null 2>&1 || true
        rc-update del zu-ui default >/dev/null 2>&1 || true
    fi
    rm -f "$SYSTEMD_UNIT" "$OPENRC_INIT"
    if ! is_test && [ "$INIT_SYSTEM" = "systemd" ]; then
        systemctl daemon-reload >/dev/null 2>&1 || true
        systemctl reset-failed zu-ui >/dev/null 2>&1 || true
    fi
}

service_stop_only() {
    if is_test || ! service_exists; then
        return 0
    fi
    if [ "$INIT_SYSTEM" = "systemd" ]; then
        systemctl stop zu-ui >/dev/null 2>&1 || true
    else
        rc-service zu-ui stop >/dev/null 2>&1 || true
    fi
}

# ---- 防火墙：不强制，只尝试放行，失败只警告 ----
firewall_allow() {
    if is_test; then
        msg "[测试模式] 跳过防火墙放行 $1/tcp。"
        return 0
    fi
    if command -v ufw >/dev/null 2>&1; then
        if ufw allow "$1/tcp" >/dev/null 2>&1; then
            msg "已用 ufw 放行面板端口 $1/tcp。"
        else
            warn "ufw 放行 $1/tcp 失败，请手动放行。"
        fi
    fi
    if command -v firewall-cmd >/dev/null 2>&1; then
        if firewall-cmd --permanent --add-port="$1/tcp" >/dev/null 2>&1 \
            && firewall-cmd --reload >/dev/null 2>&1; then
            msg "已用 firewalld 放行面板端口 $1/tcp。"
        else
            warn "firewalld 放行 $1/tcp 失败（可能未运行），请手动确认。"
        fi
    fi
    msg "提示：请确保云厂商安全组/防火墙已放行面板端口 $1/tcp（节点端口也需自行放行）。"
}

# ---- 输入校验 ----
valid_port() {
    case "$1" in
        ''|*[!0-9]*) return 1 ;;
    esac
    _vp="$1"
    while [ "${#_vp}" -gt 1 ]; do
        case "$_vp" in
            0*) _vp="${_vp#0}" ;;
            *) break ;;
        esac
    done
    if [ "$_vp" -ge 1 ] && [ "$_vp" -le 65535 ]; then
        NORMALIZED_PORT="$_vp"
        return 0
    fi
    return 1
}

valid_username() {
    case "$1" in
        ''|*[!A-Za-z0-9._-]*) return 1 ;;
        *) return 0 ;;
    esac
}

valid_password() {
    case "$1" in
        ''|*[!A-Za-z0-9._@#%+=,!-]*) return 1 ;;
        *) return 0 ;;
    esac
}

valid_path() {
    _vpath="$1"
    case "$_vpath" in
        /*) ;;
        *) _vpath="/$_vpath" ;;
    esac
    while [ "${#_vpath}" -gt 1 ]; do
        case "$_vpath" in
            */) _vpath="${_vpath%/}" ;;
            *) break ;;
        esac
    done
    case "$_vpath" in
        /|*//*|*[!A-Za-z0-9/_-]*) return 1 ;;
    esac
    NORMALIZED_PATH="$_vpath"
    return 0
}

# ---- 交互输入 ----
# prompt_default <提示> <默认值>，结果 PROMPT_VALUE，PROMPT_ENTERED=是否手输
prompt_default() {
    printf '%s [%s]: ' "$1" "$2"
    IFS= read -r _pd_input || _pd_input=""
    if [ -n "$_pd_input" ]; then
        PROMPT_VALUE="$_pd_input"
        PROMPT_ENTERED="1"
    else
        PROMPT_VALUE="$2"
        PROMPT_ENTERED=""
    fi
}

# prompt_required <提示>，空/EOF 返回失败，结果 PROMPT_VALUE
prompt_required() {
    printf '%s: ' "$1"
    IFS= read -r _pr_input || return 1
    [ -n "$_pr_input" ] || return 1
    PROMPT_VALUE="$_pr_input"
    PROMPT_ENTERED="1"
    return 0
}

# prompt_password <提示> <默认值(可空)>，终端下隐藏输入
prompt_password() {
    if [ -n "$2" ]; then
        printf '%s [直接回车用默认值]: ' "$1"
    else
        printf '%s: ' "$1"
    fi
    if [ -t 0 ]; then
        stty -echo 2>/dev/null || true
        IFS= read -r _pp_input
        _pp_rc=$?
        stty echo 2>/dev/null || true
        printf '\n'
        [ "$_pp_rc" -eq 0 ] || _pp_input=""
    else
        IFS= read -r _pp_input || _pp_input=""
    fi
    if [ -n "$_pp_input" ]; then
        PROMPT_VALUE="$_pp_input"
        PROMPT_ENTERED="1"
    else
        PROMPT_VALUE="$2"
        PROMPT_ENTERED=""
    fi
}

# ---- 当前设置（data.json 为准，服务文件参数兜底）----
json_num() {
    sed -n "s/.*\"$2\"[[:space:]]*:[[:space:]]*\([0-9][0-9]*\).*/\1/p" "$1" 2>/dev/null | head -n 1
}

json_str() {
    sed -n "s/.*\"$2\"[[:space:]]*:[[:space:]]*\"\([^\"]*\)\".*/\1/p" "$1" 2>/dev/null | head -n 1
}

read_settings() {
    CUR_PORT=""
    CUR_PATH=""
    CUR_USER=""
    if [ -f "$DATA_JSON" ]; then
        for _rs_key in panelPort panel_port listenPort port; do
            CUR_PORT="$(json_num "$DATA_JSON" "$_rs_key")"
            [ -n "$CUR_PORT" ] && break
        done
        for _rs_key in panelPath panel_path basePath path; do
            CUR_PATH="$(json_str "$DATA_JSON" "$_rs_key")"
            [ -n "$CUR_PATH" ] && break
        done
        for _rs_key in panelUsername panel_username username; do
            CUR_USER="$(json_str "$DATA_JSON" "$_rs_key")"
            [ -n "$CUR_USER" ] && break
        done
    fi
    if [ -z "$CUR_PORT" ]; then
        for _rs_file in "$SYSTEMD_UNIT" "$OPENRC_INIT"; do
            if [ -f "$_rs_file" ]; then
                CUR_PORT="$(sed -n 's/.*-port[= ]\([0-9][0-9]*\).*/\1/p' "$_rs_file" | head -n 1)"
                [ -n "$CUR_PORT" ] && break
            fi
        done
    fi
    if [ -z "$CUR_PATH" ]; then
        for _rs_file in "$SYSTEMD_UNIT" "$OPENRC_INIT"; do
            if [ -f "$_rs_file" ]; then
                CUR_PATH="$(sed -n 's/.*-path[= ]\(\/[^ "]*\).*/\1/p' "$_rs_file" | head -n 1)"
                [ -n "$CUR_PATH" ] && break
            fi
        done
    fi
}

# ---- 公网 IP 探测：v4 优先，纯 v6 显示 [IPv6]；每请求最多 1 秒，
#      v4+v6 合计最多约 2 秒，失败回退本机 IP，绝不长时间阻塞菜单 ----
get_public_ip() {
    [ -n "$IP_CHECKED" ] && return 0
    IP_CHECKED="1"
    PUBLIC_IP_DISPLAY=""
    if [ -n "${ZULPO_PUBLIC_IP:-}" ]; then
        case "$ZULPO_PUBLIC_IP" in
            *:*) PUBLIC_IP_DISPLAY="[$ZULPO_PUBLIC_IP]" ;;
            *)   PUBLIC_IP_DISPLAY="$ZULPO_PUBLIC_IP" ;;
        esac
        return 0
    fi
    if is_test; then
        PUBLIC_IP_DISPLAY="127.0.0.1"
        return 0
    fi
    _ip_v4="$(curl -4 -fsS --connect-timeout 1 --max-time 1 https://api.ipify.org 2>/dev/null)"
    case "$_ip_v4" in
        ''|*[!0-9.]*) _ip_v4="" ;;
    esac
    if [ -n "$_ip_v4" ]; then
        PUBLIC_IP_DISPLAY="$_ip_v4"
        return 0
    fi
    _ip_v6="$(curl -6 -fsS --connect-timeout 1 --max-time 1 https://api6.ipify.org 2>/dev/null)"
    case "$_ip_v6" in
        *:*)
            case "$_ip_v6" in
                *[!0-9A-Fa-f:.]*) _ip_v6="" ;;
            esac
            ;;
        *) _ip_v6="" ;;
    esac
    if [ -n "$_ip_v6" ]; then
        PUBLIC_IP_DISPLAY="[$_ip_v6]"
        return 0
    fi
    if command -v ip >/dev/null 2>&1; then
        _ip_v4="$(ip -4 -o addr show scope global 2>/dev/null | sed -n 's/.*inet \([0-9.]*\)\/.*/\1/p' | head -n 1)"
        if [ -n "$_ip_v4" ]; then
            PUBLIC_IP_DISPLAY="$_ip_v4"
            return 0
        fi
        _ip_v6="$(ip -6 -o addr show scope global 2>/dev/null | sed -n 's/.*inet6 \([0-9A-Fa-f:]*\)\/.*/\1/p' | head -n 1)"
        if [ -n "$_ip_v6" ]; then
            PUBLIC_IP_DISPLAY="[$_ip_v6]"
            return 0
        fi
    fi
}

access_url() {
    # access_url <端口> <路径>
    get_public_ip
    if [ -n "$PUBLIC_IP_DISPLAY" ]; then
        printf 'http://%s:%s%s' "$PUBLIC_IP_DISPLAY" "$1" "$2"
    else
        printf 'http://<服务器IP>:%s%s' "$1" "$2"
    fi
}

# ---- 运行状态 ----
proc_running() {
    # proc_running <程序路径> [第二个参数]：按 argv[0] 精确匹配，
    # 避免把命令行里提到该路径的 shell/grep 误判为运行中。
    if command -v pgrep >/dev/null 2>&1 && [ -d /proc ]; then
        for _proc_pid in $(pgrep -f "$1" 2>/dev/null); do
            [ "$_proc_pid" = "$$" ] && continue
            _proc_cmd="$(tr '\0' ' ' < "/proc/$_proc_pid/cmdline" 2>/dev/null)"
            case "$_proc_cmd" in
                "$1"|"$1 "*)
                    if [ -n "${2:-}" ]; then
                        case "$_proc_cmd" in
                            "$1 $2"|"$1 $2 "*) return 0 ;;
                            *) continue ;;
                        esac
                    fi
                    return 0
                    ;;
            esac
        done
        return 1
    fi
    ps 2>/dev/null | grep -F "$1" | grep -v grep >/dev/null 2>&1
}

panel_running() {
    if ! is_test; then
        if [ -f "$SYSTEMD_UNIT" ] && command -v systemctl >/dev/null 2>&1; then
            if command -v timeout >/dev/null 2>&1; then
                timeout 2 systemctl is-active --quiet zu-ui 2>/dev/null && return 0
            else
                systemctl is-active --quiet zu-ui 2>/dev/null && return 0
            fi
            # 服务未激活时再看进程（手动启动的情况）
        elif [ -f "$OPENRC_INIT" ] && command -v rc-service >/dev/null 2>&1; then
            if command -v timeout >/dev/null 2>&1; then
                timeout 2 rc-service zu-ui status >/dev/null 2>&1 && return 0
            else
                rc-service zu-ui status >/dev/null 2>&1 && return 0
            fi
        fi
    fi
    if [ -f "$PIDFILE" ]; then
        _pr_pid="$(cat "$PIDFILE" 2>/dev/null)"
        case "$_pr_pid" in
            ''|*[!0-9]*) ;;
            *) kill -0 "$_pr_pid" 2>/dev/null && return 0 ;;
        esac
    fi
    proc_running "$PANEL_BIN"
}

core_running() {
    proc_running "$CORE_BIN" run
}

core_version_display() {
    if [ -x "$CORE_BIN" ]; then
        _cv="$("$CORE_BIN" version 2>/dev/null | head -n 1)"
        # 输出形如 sing-box version 1.14.10，只取版本号
        _cv="$(printf '%s' "$_cv" | sed -n 's/.*version[[:space:]]\([0-9][0-9.]*\).*/\1/p')"
        if [ -n "$_cv" ]; then
            printf '%s' "$_cv"
            return 0
        fi
    fi
    printf '未知'
}

show_status() {
    read_settings
    if [ -f "$PANEL_BIN" ] || service_exists; then
        if panel_running; then
            msg "面板状态：运行中"
        else
            msg "面板状态：未运行"
        fi
    elif [ -f "$DATA_JSON" ]; then
        msg "面板状态：未安装（数据保留在 $DATA_DIR，重装可恢复）"
    else
        msg "面板状态：未安装"
    fi
    if [ -f "$CORE_BIN" ]; then
        if core_running; then
            msg "核心状态：运行中（sing-box $(core_version_display)）"
        else
            msg "核心状态：未运行（sing-box $(core_version_display)）"
        fi
    else
        msg "核心状态：未安装"
    fi
    if [ -n "$CUR_PORT" ] && [ -n "$CUR_PATH" ]; then
        msg "访问地址：$(access_url "$CUR_PORT" "$CUR_PATH")"
        [ -n "$CUR_USER" ] && msg "账号：$CUR_USER"
    elif [ -f "$PANEL_BIN" ] || service_exists; then
        msg "访问地址：未知（data.json 未生成或无法解析）"
    else
        msg "访问地址：安装后显示"
    fi
    msg "管理命令：zu-ui（zu 兼容）"
    msg "----------------------------------------"
}

# ---- 安装 ----
do_install() {
    # do_install <fixed|manual>
    require_root || return 1
    case "$ROOT" in
        *" "*) die "ZULPO_TEST_ROOT 不能包含空格。" ;;
    esac
    detect_arch
    detect_init
    ensure_tools

    if [ "$1" = "fixed" ]; then
        _di_port="8843"
        _di_user="zulpo"
        _di_pass="zulpo"
        _di_path="/zulpo"
        msg "固定安装：端口 8843，账号 zulpo，路径 /zulpo"
    else
        msg "手动安装（直接回车使用 [] 里的默认值）："
        prompt_default "面板端口" "8843"
        valid_port "$PROMPT_VALUE" || die "端口无效：$PROMPT_VALUE（须为 1-65535）。"
        _di_port="$NORMALIZED_PORT"
        prompt_default "账号" "zulpo"
        _di_user="$PROMPT_VALUE"
        valid_username "$_di_user" || die "账号无效（仅允许字母、数字、. _ -）。"
        prompt_password "密码" "zulpo"
        _di_pass="$PROMPT_VALUE"
        _di_pass_entered="$PROMPT_ENTERED"
        valid_password "$_di_pass" || die "密码无效（仅允许字母、数字及 . _ @ # % + = , ! -）。"
        if [ -n "$_di_pass_entered" ]; then
            prompt_password "再次输入密码" ""
            [ "$PROMPT_VALUE" = "$_di_pass" ] || die "两次密码不一致，已取消安装。"
        fi
        prompt_default "面板路径" "/zulpo"
        valid_path "$PROMPT_VALUE" || die "路径无效：$PROMPT_VALUE（示例 /zulpo，仅允许字母、数字、/ _ -）。"
        _di_path="$NORMALIZED_PATH"
    fi

    _di_has_data=""
    if [ -f "$DATA_JSON" ]; then
        _di_has_data="1"
        warn "检测到已有数据 $DATA_JSON，将保留原有设置与节点；本次填写的端口/账号/密码/路径仅首次初始化生效，不会覆盖已有 data.json（如需改设置请用菜单 4-7）。"
    fi

    STAGE_DIR="$(mktemp -d "${TMPDIR:-/tmp}/zu-ui.XXXXXX")" || die "创建临时目录失败。"
    # 先把面板与核心都准备好，下载失败时旧安装不受影响、直接退出。
    acquire_panel
    acquire_core

    service_stop_only
    mkdir -p "$BIN_DIR" "$DATA_DIR" || die "创建目录失败：$BIN_DIR / $DATA_DIR"
    chmod 700 "$DATA_DIR" 2>/dev/null || true
    install_file "$PANEL_SRC" "$PANEL_BIN" 755 || die "安装面板程序失败：$PANEL_BIN"
    if [ -n "$CORE_SRC" ]; then
        install_file "$CORE_SRC" "$CORE_BIN" 755 || die "安装 sing-box 核心失败：$CORE_BIN"
        msg "sing-box 核心已安装：$CORE_BIN"
    fi
    if [ -n "$ZU_SRC" ]; then
        if [ "$ZU_SRC" = "$ZU_BIN" ]; then
            chmod +x "$ZU_BIN" 2>/dev/null || true
        else
            install_file "$ZU_SRC" "$ZU_BIN" 755 || warn "安装管理命令 zu-ui 失败，可继续用 install.sh 管理。"
        fi
        # zu 兼容别名指向 zu-ui
        ln -sf "$ZU_BIN" "$ZU_ALIAS" 2>/dev/null || warn "创建 zu 兼容别名失败（不影响 zu-ui 命令）。"
    else
        warn "未能安装管理命令 zu-ui（脚本不是以文件方式运行）。请把 install.sh 下载成文件后运行，或手动复制为 /usr/local/bin/zu-ui。"
    fi
    if [ -n "$_di_has_data" ]; then
        write_service 0 "$_di_port" "$_di_user" "$_di_pass" "$_di_path" || die "写服务文件失败。"
    else
        write_service 1 "$_di_port" "$_di_user" "$_di_pass" "$_di_path" || die "写服务文件失败。"
    fi
    cleanup_stage

    # 保留数据重装时实际端口以 data.json 为准，防火墙放行实际端口。
    read_settings
    if [ -n "$_di_has_data" ] && [ -n "$CUR_PORT" ]; then
        firewall_allow "$CUR_PORT"
    else
        firewall_allow "$_di_port"
    fi
    if ! service_enable_start; then
        die "面板服务启动失败（程序与数据已保留，可修复后用菜单 3 重启，或查看服务日志）。"
    fi
    # 首次启动已生成 data.json 后，服务改写为只带 -data，
    # 之后设置以 data.json 为准，旧密码也不再留在服务文件里。
    if [ -z "$_di_has_data" ] && ! is_test; then
        _di_wait=0
        while [ ! -f "$DATA_JSON" ] && [ "$_di_wait" -lt 5 ]; do
            sleep 1
            _di_wait=$((_di_wait + 1))
        done
        if [ -f "$DATA_JSON" ]; then
            write_service 0 "$_di_port" "$_di_user" "$_di_pass" "$_di_path" || warn "服务文件改写为 -data 模式失败（不影响本次运行）。"
            if [ "$INIT_SYSTEM" = "systemd" ]; then
                systemctl daemon-reload >/dev/null 2>&1 || true
            fi
        else
            warn "尚未看到 $DATA_JSON，服务文件保留初始化参数；若面板未正常初始化请查看服务日志。"
        fi
    fi

    read_settings
    _di_show_port="${CUR_PORT:-$_di_port}"
    _di_show_path="${CUR_PATH:-$_di_path}"
    msg "========================================"
    msg "安装完成。"
    msg "访问地址：$(access_url "$_di_show_port" "$_di_show_path")"
    if [ -n "$_di_has_data" ]; then
        msg "账号：沿用保留数据中的原有账号。"
    else
        msg "账号：$_di_user"
        if [ "$_di_user" = "zulpo" ] && [ "$_di_pass" = "zulpo" ]; then
            warn "当前是默认密码，请立即用菜单 6 修改密码（账号用菜单 5 修改）！"
        fi
    fi
    msg "管理命令：zu-ui（输入 zu-ui 弹出菜单，zu 兼容）"
    msg "数据目录：$DATA_DIR"
    msg "========================================"
    return 0
}

# ---- 重启 / 修改设置 ----
require_installed() {
    if [ ! -f "$PANEL_BIN" ]; then
        err "面板未安装，请先用菜单 1 或 2 安装。"
        return 1
    fi
    return 0
}

do_restart() {
    require_root || return 1
    require_installed || return 1
    detect_init
    if ! service_exists; then
        err "服务文件不存在，请重新安装（菜单 1 或 2，数据会保留）。"
        return 1
    fi
    if service_restart; then
        read_settings
        msg "面板已重启。"
        if [ -n "$CUR_PORT" ] && [ -n "$CUR_PATH" ]; then
            msg "访问地址：$(access_url "$CUR_PORT" "$CUR_PATH")"
        fi
        return 0
    fi
    err "面板重启失败，请查看服务日志（systemd: journalctl -u zu-ui -n 50 --no-pager；OpenRC: $DATA_DIR/service.log）。"
    return 1
}

# do_modify <port|username|password|path>
do_modify() {
    require_root || return 1
    require_installed || return 1
    detect_init
    if [ ! -f "$DATA_JSON" ]; then
        err "面板尚未初始化（$DATA_JSON 不存在），请先安装并启动面板。"
        return 1
    fi
    case "$1" in
        port)
            prompt_required "新面板端口" || { msg "已取消。"; return 1; }
            valid_port "$PROMPT_VALUE" || { err "端口无效：$PROMPT_VALUE（须为 1-65535）。"; return 1; }
            _dm_value="$NORMALIZED_PORT"
            _dm_flag="-set-port"
            _dm_label="面板端口"
            ;;
        username)
            prompt_required "新账号" || { msg "已取消。"; return 1; }
            valid_username "$PROMPT_VALUE" || { err "账号无效（仅允许字母、数字、. _ -）。"; return 1; }
            _dm_value="$PROMPT_VALUE"
            _dm_flag="-set-username"
            _dm_label="账号"
            ;;
        password)
            prompt_password "新密码" ""
            [ -n "$PROMPT_VALUE" ] || { msg "已取消。"; return 1; }
            valid_password "$PROMPT_VALUE" || { err "密码无效（仅允许字母、数字及 . _ @ # % + = , ! -）。"; return 1; }
            _dm_value="$PROMPT_VALUE"
            prompt_password "再次输入新密码" ""
            [ "$PROMPT_VALUE" = "$_dm_value" ] || { err "两次密码不一致，未修改。"; return 1; }
            _dm_flag="-set-password"
            _dm_label="密码"
            ;;
        path)
            prompt_required "新面板路径（示例 /zulpo）" || { msg "已取消。"; return 1; }
            valid_path "$PROMPT_VALUE" || { err "路径无效：$PROMPT_VALUE（示例 /zulpo，仅允许字母、数字、/ _ -）。"; return 1; }
            _dm_value="$NORMALIZED_PATH"
            _dm_flag="-set-path"
            _dm_label="面板路径"
            ;;
        *)
            err "未知修改项：$1"
            return 1
            ;;
    esac
    if ! "$PANEL_BIN" -data "$DATA_DIR" "$_dm_flag" "$_dm_value"; then
        err "修改$_dm_label失败（面板程序返回错误），未重启服务。"
        return 1
    fi
    msg "$_dm_label已修改，正在重启面板..."
    if service_exists; then
        if ! service_restart; then
            err "设置已保存，但面板重启失败，请查看服务日志。"
            return 1
        fi
    else
        warn "服务文件不存在，设置已保存，重新安装后生效。"
    fi
    if [ "$1" = "port" ]; then
        firewall_allow "$_dm_value"
    fi
    read_settings
    if [ -n "$CUR_PORT" ] && [ -n "$CUR_PATH" ]; then
        msg "访问地址：$(access_url "$CUR_PORT" "$CUR_PATH")"
    fi
    return 0
}

# ---- 卸载 ----
do_uninstall_keep() {
    require_root || return 1
    detect_init
    if [ ! -f "$PANEL_BIN" ] && ! service_exists; then
        msg "面板未安装，无需卸载。"
        if [ -f "$DATA_JSON" ]; then
            msg "数据仍保留在 $DATA_DIR（完全删除请用菜单 9）。"
        fi
        return 0
    fi
    service_stop_remove
    rm -f "$PANEL_BIN" "$ZU_BIN" "$ZU_ALIAS"
    msg "已卸载面板程序与服务，管理命令 zu-ui 与 zu 已删除。"
    msg "数据保留在 $DATA_DIR，sing-box 核心保留在 $CORE_BIN；重新运行 install.sh 安装即可恢复原有设置与节点。"
    return 0
}

do_uninstall_full() {
    require_root || return 1
    detect_init
    msg "完全卸载将删除：面板程序、服务、管理命令 zu-ui 与 zu、sing-box 核心，以及全部数据 $DATA_DIR（节点、证书、日志），不可恢复。"
    printf '确认完全卸载请输入 yes: '
    IFS= read -r _du_confirm || _du_confirm=""
    if [ "$_du_confirm" != "yes" ]; then
        msg "已取消完全卸载。"
        return 1
    fi
    case "$DATA_DIR" in
        */etc/zu-ui) ;;
        *) die "数据目录路径异常（$DATA_DIR），拒绝删除。" ;;
    esac
    service_stop_remove
    rm -f "$PANEL_BIN" "$CORE_BIN" "$ZU_BIN" "$ZU_ALIAS"
    rm -rf "$DATA_DIR"
    msg "已完全卸载：面板、服务、zu-ui 与 zu、sing-box 核心与全部数据均已删除。"
    return 0
}

# ---- 菜单 ----
pause_if_tty() {
    if [ -t 0 ]; then
        printf '按回车返回菜单...'
        IFS= read -r _pause_dummy || true
    fi
}

show_menu() {
    # 不清屏；先立即打印菜单选项，再显示状态（状态含网络探测，
    # 已限时约 2 秒），避免慢网络时清屏后长时间空白。
    msg "========================================"
    msg "  zu-ui（sing-box 单机面板）"
    msg "========================================"
    msg "  1  安装（固定：端口 8843，账号 zulpo，路径 /zulpo）"
    msg "  2  安装（手动：填写端口/账号/密码/路径）"
    msg "  3  重启面板"
    msg "  4  修改面板端口"
    msg "  5  修改账号"
    msg "  6  修改密码"
    msg "  7  修改路径"
    msg "  8  卸载（保留数据，重装恢复）"
    msg "  9  完全卸载（程序+数据+核心全删）"
    msg "  0  退出"
    msg "----------------------------------------"
    show_status
}

menu_loop() {
    while true; do
        show_menu
        printf '请输入数字并回车: '
        if ! IFS= read -r _menu_choice; then
            printf '\n'
            return 0
        fi
        case "$_menu_choice" in
            1) do_install fixed; pause_if_tty ;;
            2) do_install manual; pause_if_tty ;;
            3) do_restart; pause_if_tty ;;
            4) do_modify port; pause_if_tty ;;
            5) do_modify username; pause_if_tty ;;
            6) do_modify password; pause_if_tty ;;
            7) do_modify path; pause_if_tty ;;
            8) do_uninstall_keep; return 0 ;;
            9) do_uninstall_full; return 0 ;;
            0) return 0 ;;
            *) msg "无效输入，请输入 0-9。"; pause_if_tty ;;
        esac
    done
}

usage() {
    msg "用法：sh install.sh            显示数字菜单"
    msg "      zu-ui                   显示数字菜单（安装后，zu 兼容）"
    msg "      sh install.sh install-fixed|install-manual|restart|uninstall-keep|uninstall-full"
}

main() {
    if [ $# -gt 0 ]; then
        case "$1" in
            install-fixed)  do_install fixed ;;
            install-manual) do_install manual ;;
            restart)        do_restart ;;
            uninstall-keep) do_uninstall_keep ;;
            uninstall-full) do_uninstall_full ;;
            -h|--help|help) usage ;;
            *) usage; return 2 ;;
        esac
        return $?
    fi
    menu_loop
}

# curl | sh 管道运行时 stdin 是脚本本身，菜单/确认输入改从终端读；
# 无终端（如自动化管道喂输入）时保持 stdin 不变。
if [ ! -t 0 ] && [ -r /dev/tty ] && (exec 9</dev/tty) 2>/dev/null; then
    main "$@" </dev/tty
else
    main "$@"
fi
