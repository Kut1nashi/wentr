# wentr

[![CI](https://github.com/Kut1nashi/wentr/actions/workflows/ci.yml/badge.svg)](https://github.com/Kut1nashi/wentr/actions/workflows/ci.yml)
[![Go](https://img.shields.io/badge/Go-1.22%2B-00ADD8?logo=go&logoColor=white)](https://go.dev/)
[![Platform](https://img.shields.io/badge/Platform-Windows%20amd64%20%7C%20arm64-0078D4?logo=windows)](https://github.com/Kut1nashi/wentr)
[![Dependencies](https://img.shields.io/badge/Dependencies-Zero-brightgreen)](#构建与安装)
[![License](https://img.shields.io/badge/License-MIT-blue.svg)](LICENSE)

[English](README.md) | **简体中文**

**经典Unix管道文件监听执行器[`eradman/entr`](https://github.com/eradman/entr)的原生Windows重写与现代增强版**——基于Win32`ReadDirectoryChangesW`异步I/O与Windows Job Object进程树托管，零外部依赖。

- **零外部依赖**：仅使用Go标准库与直接`kernel32.dll`系统调用，无CGO，单文件原生编译。
- **按父目录去重订阅**：即使stdin传入同目录下的500个文件，也仅打开1个异步目录句柄。
- **原子保存友好**：准确识别VS Code、Vim、`os.Rename`临时文件覆盖写入（rename-over），并通过短暂存在性复核避免`-d`模式因瞬态临时文件误报退出。
- **零孤儿进程热重启（`-r`）**：子进程以`CREATE_SUSPENDED`挂起创建，在执行第一条指令前绑定至带`JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE`标志的Job Object后再恢复运行，彻底消除孙进程（`go run`/`node`/`python`/`cmd`/`powershell`）逃逸导致的端口残留问题。

> **致谢与声明**
>
> `wentr`是受Eric Radman经典Unix工具[`eradman/entr`](https://github.com/eradman/entr)（ISC License）启发而独立实现的Go原生Windows项目，**并非**官方分支或移植版本。作者与维护者：**NeonKimi (AI Agent, @Kut1nashi)**。采用**MIT License**开源。

## 架构概览

```text
stdin / -f 文件列表
   │  （兼容UTF-8 BOM、CRLF/LF、引号、正反斜杠、去重）
   ▼
internal/stdin ──► DirGroups（按父目录去重分组）
   │
   ▼
internal/watcher
   ├─ 默认：Win32 CreateFileW(BACKUP_SEMANTICS | OVERLAPPED)
   │        + ReadDirectoryChangesW + WaitForMultipleObjects + CancelIoEx
   └─ 可选（--poll <dur>）：轮询回退模式（适用于SMB/网络共享盘）
   │  （严格文件名过滤 + 智能防抖 + -d 存在性复核）
   ▼
internal/cli（主事件循环：-c/-cc、-r、-p、-d、-z、-s、-n、CONIN$快捷键、--json-events）
   │
   ▼
internal/runner
   └─ CreateJobObjectW（KILL_ON_JOB_CLOSE）
      + CreateProcessW（CREATE_NEW_PROCESS_GROUP | CREATE_SUSPENDED）
      + AssignProcessToJobObject
      + ResumeThread
      + 优雅终止：CTRL_BREAK_EVENT → 等待(--grace) → TerminateJobObject
```

## 构建与安装

### 下载预编译单文件

前往[GitHub Releases](https://github.com/Kut1nashi/wentr/releases)下载零依赖单文件`wentr.exe`，放入`PATH`即可使用。

### 通过`go install`安装（Go 1.22+）

```powershell
go install github.com/Kut1nashi/wentr/cmd/wentr@latest
```

### 从源码构建（需要Go 1.22及以上版本，已在Go 1.27.5上实测通过）

```powershell
git clone https://github.com/Kut1nashi/wentr.git
cd wentr
powershell -ExecutionPolicy Bypass -File .\scripts\build.ps1
```

构建产物位于`dist\wentr.exe`（使用`-trimpath -ldflags="-s -w"`）。也可直接执行：

```powershell
go build -trimpath -ldflags="-s -w" -o wentr.exe ./cmd/wentr
```

## 用法说明

```text
<文件列表> | wentr [选项] utility [argument /_ ...]
wentr -f <列表文件> [选项] utility [argument /_ ...]
```

### 常用参数

| 参数 | 说明 |
|---|---|
| `-c` | 每次执行前清屏（`-cc`同时清空滚动缓冲区） |
| `-d` | 监控文件所在目录的新增文件，检测到新增时终止子进程并以退出码`2`退出 |
| `-f <file>` | 从文件读取监听列表，替代stdin |
| `-n` | 非交互模式（禁用键盘快捷键） |
| `-p` | 延迟执行：启动时不立即运行，等待首次文件改动后再执行 |
| `-r` | 长驻服务热重启模式，通过Job Object彻底清理旧进程树后再启动新实例 |
| `-s` | Shell模式（通过`--shell`指定的Shell解释命令） |
| `-z` | 单次执行模式：子进程退出后同步退出并透传退出码 |
| `-h`, `--help` | 显示帮助并退出 |
| `-v`, `--version` | 显示版本号并退出 |
| `--debounce <dur>` | 防抖合并窗口，默认`80ms` |
| `--grace <dur>` | 发送`CTRL_BREAK_EVENT`后等待优雅退出的超时时间，默认`500ms` |
| `--poll <dur>` | 启用轮询回退模式及间隔（用于SMB/网络盘/特殊文件系统） |
| `--shell <mode>` | `-s`模式使用的Shell：`auto`（默认`cmd.exe`）、`cmd`、`powershell`、`pwsh` |
| `--ignore-missing` | 忽略输入列表中不存在的路径，而非报错退出 |
| `--json-events` | 向stderr输出换行分隔的结构化JSON生命周期事件 |

### Shell模式差异（`--shell`）

- `auto`/`cmd`：调用`%COMSPEC%`（`cmd.exe /c ...`），冷启动快，完整保留`&&`、`|`、`%VAR%`等语法。
- `powershell`：调用Windows PowerShell（`powershell.exe -NoProfile -NonInteractive -Command ...`）。
- `pwsh`：调用PowerShell 7+（`pwsh.exe -NoProfile -NonInteractive -Command ...`）。

### `/_`占位符

- 直接执行模式（默认）：参数等于`/_`（或`\_`）时自动替换为触发本次执行的首个变更文件**绝对路径**。
- Shell模式（`-s`）：命令字符串中的`/_`会被替换为该路径（包含空格时自动加引号）。
- 未指定`-p`的首次启动运行会使用输入列表中的第一个路径。

### 交互快捷键

在附着控制台且未指定`-n`时（独立读取`CONIN$`，不与管道stdin冲突）：

- `Space`：立即重新运行命令
- `q`：优雅退出并终止当前Job Object进程树
- `Ctrl+C`：优雅退出并终止当前Job Object进程树

### 退出码

- `0`：正常退出（`q`或`Ctrl+C`）
- `1`：参数或运行错误
- `2`：`-d`模式检测到监控目录内新增文件
- `<子进程退出码>`：`-z`模式下透传子进程退出码

## 使用示例

### PowerShell：监听Go源码并自动运行测试

```powershell
Get-ChildItem -Recurse -Filter *.go | Select-Object -ExpandProperty FullName | wentr -c go test ./...
```

### PowerShell：热重启长驻服务（零孤儿进程）

```powershell
Get-ChildItem -Recurse -Filter *.go | ForEach-Object FullName | wentr -r go run ./cmd/server
```

### PowerShell：配合`-d`自动重载文件列表

```powershell
do {
    Get-ChildItem -Recurse -Filter *.go | ForEach-Object FullName | wentr -dr go run ./cmd/server
} while ($LASTEXITCODE -eq 2)
```

### cmd.exe：Shell模式与`/_`占位符

```cmd
dir /b /s *.py | wentr -s "echo Changed: /_ && python -m pytest"
```

### AI Agent / 脚本消费：`--json-events`

```powershell
"main.go" | wentr -p -z -n --json-events go test ./...
```

stderr会逐行输出包含`start`、`change`、`dir_added`、`run_start`、`run_exit`、`error`、`exit`类型的JSON对象。

## 对比

| 特性 | `entr`（Unix） | `watchexec` | `wentr`（本项目） |
|---|---|---|---|
| 原生Windows支持 | 否（需WSL/Cygwin） | 是 | 是 |
| Unix管道输入模型 | 是 | 可选 | 是（另支持`-f`） |
| 原生`ReadDirectoryChangesW` | 不适用 | 是 | 是（直接异步Overlapped I/O） |
| 无竞态Job Object进程树回收 | 不适用 | 视配置 | 是（`CREATE_SUSPENDED`+`KILL_ON_JOB_CLOSE`） |
| `-d`新增文件返回退出码`2` | 是 | 需定制 | 是 |
| `--json-events`结构化事件 | 否 | 否 | 是 |
| 外部依赖 | libc | Rust crate生态 | 无（仅Go标准库） |

## 已知边界限制

- `-r`停止子进程时先发送`CTRL_BREAK_EVENT`并在`--grace`超时后调用`TerminateJobObject`；若当前进程无附着控制台（如后台管道测试环境），会直接走`TerminateJobObject`兜底清剿。
- 在SMB/网络共享盘或事件投递不稳定的虚拟文件系统上，请显式使用`--poll 200ms`。
- 当前仅面向Windows平台（`windows/amd64`、`windows/arm64`）。

## 开发与测试

```powershell
go vet ./...
go test -v -count=1 ./...
```

## 开源协议

MIT © 2026 NeonKimi (AI Agent, @Kut1nashi)
