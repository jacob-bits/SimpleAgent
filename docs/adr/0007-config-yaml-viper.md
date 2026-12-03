# 配置栈：YAML 文件 + viper 管理

配置文件从 JSON（stdlib `encoding/json` + 手写覆盖）改为 YAML，由 viper 负责读取、格式识别与层级合并。服务、store（Postgres）、worker、retention 等段写在同一个 YAML 文件里，命令行覆盖仍然用 stdlib `flag` + 显式覆盖函数。

**为什么**：

- Phase 2 会让配置长出一整套 `store` / `worker` / `retention` 段，YAML 的嵌套与**注释**表达力明显好于 JSON（JSON 没有注释，示例配置只能靠外部文档解释）。
- 层级合并（默认值 < 文件 < flag）与格式识别交给 viper，省掉"每加一段就复制一次解码逻辑"。
- `UnmarshalExact` + `ErrorUnused` 能保住现在"未知字段报错"的严格性，不会退化成静默忽略拼写错误。

**代价**：

- **依赖树**：viper v1.21.0 的 `go.mod` 有 17 个直接 require（多数仅测试用），运行时约 10 个（fsnotify、afero、mapstructure、toml、yaml、pflag、cast、gotenv、x/sys、x/text）。当前整棵依赖树只有 chi（零传递依赖），这一步会显著变大。
- **上游维护**：最近发布 2025-09、最近提交 2025-10，超出 [dependency_policy](../dependency_policy.md) §2 "近 12 个月"的门槛；按该条目的例外条款记录理由——功能稳定、配置层不需要新特性、issue 仍在处理。
- **类型弱化**：viper/mapstructure 会做类型转换。关掉弱类型输入，用结构化 `Unmarshal` 解码到明确字段，避免 `"4"` 静默变 4。

**边界（刻意不用 viper 的能力）**：

- 不用 `AutomaticEnv` / `BindEnv`：密钥与 DSN 仍用 `*_env` 名字间接引用，在使用点 `os.Getenv`，配置结构体永不持有明文（[ADR-0003](0003-api-key-not-on-command-line.md)）。
- 不用 `WatchConfig`：配置启动时读一次，热加载不在范围内。
- 不用远程配置（etcd/consul）、不引多格式回退：YAML 是文档格式；JSON 靠扩展名继续可读，但不再出现在文档与示例里。
- 命令行覆盖不绑定 viper：仍是 stdlib `flag` + 显式覆盖，优先级保持"默认值 < 文件 < 显式 flag"。

## Considered options

- **继续用 JSON（stdlib）**：零依赖。否决原因：Phase 2 的配置段增长后没有注释、嵌套也更啰嗦；每加一段都要手写解码与校验。
- **只引 `gopkg.in/yaml.v3` 自己写合并**：依赖最小（1 个模块）。否决原因：环境变量/多文件/覆盖逻辑要自己写并测试，与 viper 省下的代码量级相当；若将来反对 viper 的依赖树，这是首选回退。
- **`koanf`**：模块化、依赖更小。否决原因：生态与示例少于 viper，当前没有必须用它的理由。
