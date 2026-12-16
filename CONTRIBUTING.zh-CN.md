# 贡献指南

[English](CONTRIBUTING.md) | [简体中文](CONTRIBUTING.zh-CN.md)

感谢你参与 ohpcd-runner 的开发。

## 开始之前

- 先读 `README.zh-CN.md`、[架构](docs/architecture.zh-CN.md) 与 `protocol/PROTOCOL.md`。
- 要改协议，先开一个议题说明。`protocol/PROTOCOL.md` 是协议的参考文本（目前仍标为草案），控制面与 Runner 必须一起改。表达式的语义要变时，先改 `protocol/expr-cases.json`，再让两边的实现都通过它。
- 较大的改动，先开一个议题写清楚问题和做法，再写代码。

## 开发

需要 Go 1.27 或更高，没有别的依赖。

```bash
make check                      # gofmt、go vet、go build、go test
scripts/build.sh linux-amd64    # 产物在 dist/linux-amd64/ohpcd-runner
```

也可以在仓库根目录直接运行 `gofmt -l .`、`go vet ./...`、`go build ./...`、`go test ./...`。

需要 bubblewrap、系统调用过滤或 `/bin/sh` 的测试只在 Linux 上运行。代码结构与各部分测试覆盖了什么，见[开发指南](docs/development.zh-CN.md)。

## 文档

文档放在 `docs/` 下，遵守下面几条：

- `docs/` 下的每份文档都有中英文两份：英文版用不带后缀的文件名，中文版的文件名以 `.zh-CN.md` 结尾。两份的小节与顺序相同，改了其中一份，同一个合并请求里改另一份。`protocol/PROTOCOL.md` 与 `docs/adr/` 下的设计记录以中文为准，另有一份英文版，文件名以 `.en.md` 结尾。
- 行为变了，文档就要跟着变。改行为的同一个合并请求里更新对应的文档。
- 只写代码确实做了的事。枚举参数、环境变量、退出码的表格旁边用 HTML 注释标出依据的源文件。

## 合并请求

1. 一个合并请求只做一件事。
2. 改了行为，就补上或改掉对应的测试。持续集成要求全部测试通过。
3. 不要提交密钥、凭据、内网地址或个人数据。每次发布之前都会扫描整个仓库。
4. 沿用现有的代码风格，注释的语言与详略和周围保持一致。

## 开发者原创声明

本项目用开发者原创声明（DCO）代替贡献者许可协议。每个提交都要带一行 `Signed-off-by:`：

```
git commit -s -m "your message"
```

签署即表示你有权按本项目的许可证提交这份补丁（全文见 https://developercertificate.org/ ）。

## 行为准则

参与本项目须遵守[行为准则](CODE_OF_CONDUCT.md)。
