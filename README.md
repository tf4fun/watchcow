# WatchCow

WatchCow 将 Docker 容器注册为飞牛 OS（fnOS）应用，让你从飞牛桌面或应用中心打开容器服务。可以用 Docker Compose 标签启用自动注册，也可以在 WatchCow 管理面板中配置容器。

[安装](#安装) · [快速开始](#使用方法) · [配置标签](#配置标签) · [开发与打包](#开发)

![WatchCow 左侧可切换配置面板和运行日志，右侧显示容器列表、端口映射、运行状态和添加配置按钮](README.assets/dashboard.png)

## 安装

按设备架构下载 `watchcow-x86.fpk`（x86-64）或 `watchcow-arm.fpk`（ARM64），在 fnOS 应用中心选择「本地安装」。[下载最新正式版](https://github.com/tf4fun/watchcow/releases/latest)

## 使用方法

### 基本用法

在 Compose 服务的 `labels` 下加入 `watchcow.enable: "true"`。下面的 Nginx 示例将容器的 `80` 端口映射到 NAS 的 `8080` 端口。

```yaml
services:
  nginx:
    image: nginx:alpine
    ports:
      - "8080:80"
    labels:
      watchcow.enable: "true"
```

保存为 `compose.yaml` 后运行 `docker compose up -d`。容器启动后，WatchCow 会将它注册为 fnOS 应用。

### Dashboard 简易配置

在 fnOS 应用中心打开 WatchCow 后，可以查看容器的镜像、端口映射、运行状态和应用配置。对还没有 WatchCow 配置的容器，在「应用配置」列点击「添加配置」，即可创建一个应用入口。通过 Docker 标签管理的容器会显示「由标签配置」。

- 有端口映射时，直接选择 NAS 上的映射端口。
- 使用 `network_mode: host` 时，手动填写容器监听的端口。
- 没有端口映射时，可以手动填写 NAS 上可访问的端口。只需要外部跳转时，填写外部地址并将端口留空。

### 运行日志

WatchCow 左侧边栏可以在「配置面板」和「运行日志」之间切换。运行日志记录三类信息，可按来源、级别和关键字筛选，页面可见时每 3 秒自动刷新（选中日志文字时暂停）：

- **Docker 事件**：容器的创建、启动、停止、退出（含退出码）、删除、OOM、健康状态变化等。非主动停止导致的非零退出会标记为警告。
- **页面操作**：打开页面、保存或删除容器配置，附带容器名称、状态码和耗时。
- **软件消息**：WatchCow 自身的运行信息，例如应用安装、卸载和错误。操作失败时会记录失败原因、连续失败次数和下次重试时间；重试间隔从 15 秒开始迅速拉长，最长 24 小时，重启容器或在配置面板保存配置会立即重新尝试。

日志写入数据目录下的 `logs/` 目录，按天和大小滚动，保留最近 7 天，总大小不超过 4 MB。页面每页显示 100 条，可翻到更早的记录；搜索和筛选覆盖保留期内的全部日志。

如需多个入口、文件关联或更细的入口权限，可以使用 Docker 标签。参见下方的[配置标签](#配置标签)。

### 完整配置示例

```yaml
services:
  memos:
    image: neosmemo/memos:stable
    ports:
      - "5230:5230"
    volumes:
      - /vol1/1000/docker/memos:/var/opt/memos
    labels:
      watchcow.enable: "true"
      watchcow.display_name: "Memos"
      watchcow.desc: "轻量级笔记应用"
      watchcow.service_port: "5230"
      watchcow.protocol: "http"
      watchcow.path: "/"
      watchcow.icon: "https://example.com/memos-icon.png"
```

仓库还提供可直接参考的 Compose 配置。[Nginx 端口映射](examples/nginx/) · [Memos 自定义应用信息](examples/memos/) · [Bilibili 外部跳转](examples/bilibili/) · [书签与本地图标](examples/bookmark/)

## 功能特性

- **自动发现** - 监听 Docker 事件，自动检测启用的容器
- **自动安装** - 生成 fnOS 应用包并自动安装
- **生命周期同步** - 容器启动/停止/销毁与 fnOS 应用状态同步
- **灵活配置** - 通过 Docker labels 自定义应用信息
- **图标支持** - 支持 HTTP URL 或本地文件 (`file://...`) 作为图标，自动转换多种格式
- **Dashboard** - 从 fnOS 应用中心打开 WatchCow，查看容器并管理已配置的入口，并在「运行日志」页查看 Docker 事件与操作记录
- **URL 重定向** - 支持 `watchcow.redirect` 配置外部链接跳转，支持 `watchcow.redirect_force_external` 强制走外部地址

## 工作原理

WatchCow 启动时立即扫描一次全部容器，之后每 15 秒重新核对。平时通过 Docker 事件及时处理容器变化。如果 Docker 启动较慢、订阅中断或漏掉事件，后续扫描会根据当前状态补齐操作。

扫描最多等待 15 秒，超时后记录错误并在下一轮重试。事件订阅建连最多等待 5 秒，失败后间隔 5 秒重连。重连后，WatchCow 会等下一轮完整扫描确认应用归属，再处理可能存在同名冲突的标签应用。旧版配置需要按镜像和端口匹配时，也会等到完整扫描确认只有一个匹配的容器才会迁移。

配置面板和桌面跳转会直接查询 Docker。查询超过 5 秒或遇到临时连接故障时，最多补发一次只读请求，两次查询共用 10 秒时限。持续失败时可在「运行日志」的「软件消息」中查看原因。

```
Docker 容器启动 (watchcow.enable=true)
        ↓
WatchCow 检测到容器事件
        ↓
提取容器配置，生成 fnOS 应用包
        ↓
appcenter-cli install-local
        ↓
应用出现在 fnOS 应用中心
```

### 容器生命周期

| Docker 事件 | fnOS 操作 |
|-------------|-----------|
| 容器启动 (已安装) | `appcenter-cli start` |
| 容器启动 (未安装) | 生成应用包 + `appcenter-cli install-local` |
| 容器停止 | `appcenter-cli stop` |
| 容器销毁 | `appcenter-cli uninstall` |

## 配置标签

### 应用级配置

| 标签 | 必需 | 默认值 | 说明 |
|------|------|--------|------|
| `watchcow.enable` | 是 | - | 设为 `"true"` 启用 |
| `watchcow.appname` | 否 | 根据容器名生成，如 `watchcow.nginx` | 应用唯一标识。自定义时使用 3–32 个 ASCII 字符，以字母或数字开头，可包含 `.`、`_`、`-` |
| `watchcow.display_name` | 否 | 容器名 | 桌面和应用中心中的显示名称 |
| `watchcow.desc` | 否 | 镜像名 | 应用描述 |
| `watchcow.version` | 否 | `1.0.0` | 应用版本 |
| `watchcow.maintainer` | 否 | `WatchCow` | 维护者 |
| `watchcow.install_volume` | 否 | 系统默认卷或 `1` | 安装卷编号；优先级高于 `appcenter-cli default-volume` |

### 入口配置（默认入口）

不带 `<entry>` 的标签定义不具名入口。应用卡片优先打开可见的不具名入口。生成包使用 `<appname>.main` 作为它的桌面入口 ID。如果已有名为 `main` 的入口，则依次尝试 `main2`、`main3`，直到找到空闲名称。旧版生成的应用在重新安装后，引用原入口 ID 的快捷方式可能需要重新添加。

端口填写 NAS 上用于访问服务的 TCP 端口。比如 Compose 使用 `"8080:80"` 时，`watchcow.service_port` 填 `"8080"`。如果映射了多个端口，可以显式指定要打开的 Web UI 端口。

| 标签 | 必需 | 默认值 | 说明 |
|------|------|--------|------|
| `watchcow.service_port` | 否 | 首个 TCP 映射的宿主机端口 | 普通入口使用此端口打开服务。跳转入口用它构造内网地址。host 网络下，打开本地服务需要显式填写监听端口 |
| `watchcow.protocol` | 否 | `http` | 协议 (`http`/`https`)；redirect 模式下用于内网地址 |
| `watchcow.path` | 否 | `/` | URL 路径；redirect 模式下会合并到内网或外部目标 URL |
| `watchcow.redirect` | 否 | - | 外部回退 URL；默认先在内网探测本地端口，探测失败或从外网访问时跳转到该地址；HTTPS fnOS 页面打开本地 HTTP 服务时浏览器无法执行探测，会直接尝试内网地址 |
| `watchcow.redirect_force_external` | 否 | `false` | 设为 `true` 时跳过内网检测，始终跳转到外部地址（适用于 Vaultwarden 等必须通过域名 HTTPS 访问的应用） |
| `watchcow.ui_type` | 否 | `url` | UI 类型 (`url` 新标签页 / `iframe` 桌面窗口) |
| `watchcow.all_users` | 否 | `true` | 访问权限 (`true` 所有用户 / `false` 仅管理员) |
| `watchcow.title` | 否 | `display_name` | 入口标题 |
| `watchcow.icon` | 否 | 自动猜测 | 图标 URL 或 `file://` 本地路径 |
| `watchcow.file_types` | 否 | - | 支持的文件类型（逗号分隔），用于文件右键菜单 |
| `watchcow.no_display` | 否 | `false` | 设为 `true` 则不在桌面显示 |
| `watchcow.control.access_perm` | 否 | `readonly` | 访问权限设置权限 |
| `watchcow.control.port_perm` | 否 | `readonly` | 端口设置权限 |
| `watchcow.control.path_perm` | 否 | `readonly` | 路径设置权限 |

### 多入口配置

使用 `watchcow.<entry>.<field>` 为管理后台、编辑器等单独配置命名入口。入口名可包含 ASCII 字母、数字、`_` 和 `-`。`_` 单独使用时保留给不具名入口的 CGI 路由。

| 标签 | 说明 |
|------|------|
| `watchcow.<entry>.service_port` | 入口端口 |
| `watchcow.<entry>.protocol` | 入口协议 |
| `watchcow.<entry>.path` | 入口路径 |
| `watchcow.<entry>.redirect` | 外部跳转 URL |
| `watchcow.<entry>.redirect_force_external` | 设为 `true` 时跳过内网检测，始终跳转到外部地址 |
| `watchcow.<entry>.ui_type` | 入口 UI 类型 |
| `watchcow.<entry>.all_users` | 入口访问权限 |
| `watchcow.<entry>.title` | 入口标题（默认：`display_name - entry`） |
| `watchcow.<entry>.icon` | 入口图标 |
| `watchcow.<entry>.file_types` | 支持的文件类型（逗号分隔），用于文件右键菜单 |
| `watchcow.<entry>.no_display` | 设为 `true` 时隐藏桌面图标。可同时用 `file_types` 注册文件右键入口 |
| `watchcow.<entry>.control.access_perm` | 访问权限设置权限：`editable`/`readonly`/`hidden` |
| `watchcow.<entry>.control.port_perm` | 端口设置权限：`editable`/`readonly`/`hidden` |
| `watchcow.<entry>.control.path_perm` | 路径设置权限：`editable`/`readonly`/`hidden` |

**多入口示例：**

```yaml
services:
  myapp:
    image: myapp:latest
    ports:
      - "8080:8080"
      - "8081:8081"
    labels:
      watchcow.enable: "true"
      watchcow.display_name: "我的应用"

      # 不具名主入口
      watchcow.service_port: "8080"
      watchcow.path: "/"
      watchcow.title: "我的应用"

      # 管理后台入口
      watchcow.admin.service_port: "8081"
      watchcow.admin.path: "/admin"
      watchcow.admin.title: "管理后台"
      watchcow.admin.all_users: "false"
      watchcow.admin.ui_type: "iframe"
```

**文件右键菜单示例：**

```yaml
labels:
  watchcow.enable: "true"
  watchcow.display_name: "文本编辑器"

  # 编辑器入口（文件右键菜单）
  watchcow.editor.service_port: "8080"
  watchcow.editor.path: "/edit"
  watchcow.editor.title: "用文本编辑器打开"
  watchcow.editor.file_types: "txt,md,json,xml"
  watchcow.editor.no_display: "true"
```

### 图标配置

WatchCow 按以下优先级获取图标：

1. **用户配置** - 通过 `watchcow.icon` 或 `watchcow.<entry>.icon` 标签指定
2. **本地图标库** - 从 WatchCow 应用文件目录查找
3. **CDN 图标库** - 从配置的 CDN 模板 URL 获取

**图标名称规则：**
- 默认入口：使用 Docker 镜像名称（如 `nginx:alpine` → `nginx`）
- 命名入口：使用入口名称（如 `watchcow.admin.service_port` → `admin`）

**CDN 配置：**

安装 WatchCow 时可配置图标 CDN 模板，默认使用 [homarr-labs/dashboard-icons](https://github.com/homarr-labs/dashboard-icons)：

```
https://cdn.jsdelivr.net/gh/homarr-labs/dashboard-icons/png/%s.png
```

其中 `%s` 会被替换为图标名称。安装后可在应用设置中修改。

**本地图标库：**

将图标文件放入 文件管理 → 应用文件 → icons 文件夹中，文件名使用镜像名（默认入口）或入口名（命名入口）：

```
icons/
├── nginx.png      # 用于 nginx 镜像的默认入口
├── memos.png      # 用于 memos 镜像的默认入口
└── admin.webp     # 用于名为 admin 的命名入口
```

**手动指定图标**

从下表选择一个值填入 `watchcow.icon`，或用 `watchcow.<entry>.icon` 为命名入口配置。

| 来源 | 标签值示例 |
|------|------------|
| HTTP 或 HTTPS | `https://example.com/icon.png` |
| NAS 上的绝对路径 | `file:///path/to/icon.png` |
| Compose 工作目录下的相对路径 | `file://./icons/icon.png` |

**支持的图标格式：**

| 格式 | 说明 |
|------|------|
| PNG | 直接使用 |
| JPEG/JPG | 自动转换为 PNG |
| WebP | 自动转换为 PNG |
| BMP | 自动转换为 PNG |
| ICO | 自动选择最高分辨率图像并转换为 PNG |

图标格式通过文件内容（magic bytes）自动检测，不依赖文件扩展名。

**相对路径说明：**

WatchCow 使用 Docker Compose 写在容器上的 `com.docker.compose.project.working_dir` 标签解析相对路径。使用普通 `docker run` 创建容器时，可以填写 NAS 上的绝对路径。

```
project/
├── compose.yaml
└── icons/
    └── myapp.png    # file://icons/myapp.png 或 file://./icons/myapp.png
```

## 开发

### 编译

```bash
# 编译当前平台
go build -o watchcow ./cmd/watchcow

# 交叉编译 fnOS (Linux amd64)
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o watchcow ./cmd/watchcow
```

### 构建本地调试包

```bash
# 编译并放入 fnos-app
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o fnos-app/app/watchcow ./cmd/watchcow

# 使用支持签名的 fnpack 构建本地调试包
cd fnos-app
fnpack build --nosign
```

### 配置 CI 发布签名

由版本标签触发的预发布和正式发布都会为 x86-64 和 ARM64 安装包签名。分支和 PR 的构建用于调试，使用 `--nosign`。

GitHub 预发布标签沿用 `vX.Y.Z.rcN`。CI 将它写成 fnpack 接受的包内版本 `X.Y.Z-N`。正式版标签 `vX.Y.Z` 对应包内版本 `X.Y.Z`。

首次申请证书时，在项目目录之外新建一个目录，执行以下命令生成私钥和证书请求。

```bash
umask 077
openssl req -new -newkey rsa:2048 -nodes -keyout developer.key -out developer.csr \
  -subj "/CN=fnOS Development/O=fnOS/OU=P1"
```

在飞牛开发者中心只上传 `developer.csr`，然后下载签发的 `developer.crt`。在签名材料目录运行以下命令，将配套的私钥和证书以原始 PEM 格式存入 GitHub Actions 仓库 Secrets。

```bash
gh secret set FNOS_DEVELOPER_KEY --repo tf4fun/watchcow < developer.key
gh secret set FNOS_DEVELOPER_CERT --repo tf4fun/watchcow < developer.crt
```

缺少任一 Secret 或签名失败时，CI 会停止发布。签名材料申请和更新步骤见[飞牛应用签名文档](https://developer.fnnas.com/docs/quick-started/app-signing)。

### 调试

```bash
./watchcow --debug
```

## 项目结构

```
watchcow/
├── cmd/watchcow/           # 程序入口
├── internal/
│   ├── docker/             # Docker 事件监控
│   └── fpkgen/             # fnOS 应用包生成
├── fnos-app/               # WatchCow 的 fnOS 应用包模板
└── examples/               # 示例配置
```

## 从 0.1 升级到 0.2

v0.2 版本进行了重构，标签名称有以下变更：

| 旧标签 (v0.1) | 新标签 (v0.2) |
|---------------|---------------|
| `watchcow.title` | `watchcow.display_name` |
| `watchcow.description` | `watchcow.desc` |
| `watchcow.port` | `watchcow.service_port` |
| `watchcow.appName` | `watchcow.appname` |

升级后需要更新容器的 labels 配置。

## FAQ

### 为什么修改了 Docker 标签后未生效？

保存 Compose 配置后，运行 `docker compose up -d`，让 Compose 按新配置重建容器。若容器已经重建但仍显示旧图标，可以清理浏览器缓存后再加载。

## 许可证

[MIT License](LICENSE)

## 致谢

- [Docker](https://www.docker.com/)
- [飞牛OS](https://www.fnnas.com/)
- [Dashboard Icons](https://github.com/homarr-labs/dashboard-icons)
