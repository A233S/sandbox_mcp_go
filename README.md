# sandbox-mcp

基于 Docker 的沙盒 MCP 服务器（Streamable HTTP 传输），供远程 LLM 客户端使用。

## 构建与运行

```bash
go build .
./sandbox-mcp                # 默认读 ./config.json（不存在则全用默认值）
./sandbox-mcp -config /path/to/config.json
```

MCP 端点：`http://server:3800/mcp`（路径可通过 `mcp_path` 自定义），文件下载：`http://server:3800/files/{id}/{filename}`。

## 配置（config.json，全部可选）

```json
{
  "port": 3800,
  "mcp_path": "/mcp",
  "default_image": "python:3.12-slim-bookworm",
  "idle_hours": 72,
  "data_dir": "./data",
  "base_url": "",
  "max_output_kb": 16
}
```

- `mcp_path`：MCP 端点路径（默认 `/mcp`）
- `max_output_kb`：命令输出默认截断上限（KB），单次调用可用工具参数 `max_output_kb` 覆盖

- `idle_hours`：沙盒空闲超过该时长后自动删除容器及数据（默认 3 天）
- `base_url`：下载链接前缀；留空则从请求的 Host header 推导
- `data_dir`：存放 `state.json`（沙盒/链接状态，重启后自动恢复）

## 工具

| 工具 | 说明 |
|---|---|
| `sandbox_init` | 创建沙盒容器（可指定 `image`），返回递增 id（从 0 开始） |
| `sandbox_list` | 列出所有沙盒（id、镜像、空闲时长） |
| `sandbox_remove` | 主动删除沙盒及其数据 |
| `sandbox_exec` | 执行 bash 命令（无 bash 回退 sh）；超时会杀掉进程；`background:true` 后台运行 |
| `sandbox_logs` | 查看后台任务日志尾部，结束时末尾有 `[exit N]` |
| `sandbox_read` | 读文件（头部显示总行数/范围，支持 offset/limit；`line_numbers:true` 才带行号） |
| `sandbox_write` | 写文件（自动创建父目录） |
| `sandbox_edit` | 精确文本替换（old_string 需唯一，或 replace_all） |
| `sandbox_glob` | 按 glob 模式找文件（支持 `**`），新→旧排序 |
| `sandbox_grep` | 正则搜索文件内容，最多返回 50 条匹配；`files_only` 只列文件名 |
| `sandbox_link` | 生成 HTTP 下载链接，实时从容器流式读取；目录自动打包为 .tar.gz |
| `sandbox_python` | 执行 python 代码；自动扫描代码中的 import，缺失的第三方包自动 pip install（`packages` 可显式补充；常见的 import 名与 pip 包名差异如 `cv2`/`PIL`/`sklearn` 会自动映射；尽力而为，装不上也照常执行代码，失败信息附在 stderr 前）；不带 id 时用一次性容器，跑完即删；带 id 且代码超过 3KB 时先保存到容器内 `/tmp/NNN.py`（NNN 为随机 3 位数）再执行，结果中会附上路径，便于后续重跑或修改 |

相对路径均相对于容器内 `/workspace`。

## 说明

- 文件读写走 Docker tar 流，二进制安全，不依赖容器内工具
- 命令输出默认截断到 `max_output_kb`（保留开头 30% + 结尾 70%，报错 traceback 不会丢），单次调用可用同名工具参数覆盖
- 超时通过容器内 GNU `timeout` 强杀进程（镜像没有 timeout 时退化为仅断开连接）
- 启动时自动预拉默认镜像
- 无鉴权、无资源限制 —— 仅限个人/内网使用，勿暴露公网
