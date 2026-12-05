# 本地门禁：与 .github/workflows/ci.yml 的 Test / Lint / Build 保持一致
# 用法：make check（CI 会跑同一套命令）
GO   ?= go
PKGS := ./...

# 测试超时：显式写死，挂住时按分钟失败，而不是撞上 CI job 的 10 分钟上限。
TEST_TIMEOUT        ?= 120s
INTEGRATION_TIMEOUT ?= 300s

# 覆盖率门槛（百分比）。调低要在 PR 里写清理由。
COVER_MIN    ?= 90
READFILE_MIN ?= 85

# 发布元数据：tag 触发时由 workflow 传入 VERSION
VERSION ?= dev
COMMIT  ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo unknown)
DATE    ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
LDFLAGS := -s -w \
	-X simpleagent/internal/version.Version=$(VERSION) \
	-X simpleagent/internal/version.Commit=$(COMMIT) \
	-X simpleagent/internal/version.Date=$(DATE)

PLATFORMS := linux/amd64 linux/arm64 darwin/amd64 darwin/arm64 windows/amd64 windows/arm64
COMMANDS  := agent server

.PHONY: check fmt fix lint vet build test cover dist test-integration cross api-spec

check: fmt vet lint build test cover cross

# 规范是生成物：改动 internal/api 的 DTO/路由后重新生成 api/openapi.yaml。
# CI 不调用本目标，只跑 make test；golden 测试会在规范过期时失败。
api-spec:
	UPDATE_OPENAPI=1 $(GO) test ./internal/api -run '^TestOpenAPISpecUpToDate$$' -count=1

# 只扫本模块的包目录：.scratch/ 缓存与 .agents/ worktree 里的 Go 源码不属于本模块
fmt:
	@dirs="$$($(GO) list -f '{{.Dir}}' $(PKGS))" || { echo "go list 失败，无法定位包目录"; exit 1; }; \
	out="$$(gofmt -l $$dirs)"; \
	if [ -n "$$out" ]; then \
		echo "以下文件未格式化，运行 make fix 修复："; \
		echo "$$out"; \
		exit 1; \
	fi

fix:
	@dirs="$$($(GO) list -f '{{.Dir}}' $(PKGS))" || { echo "go list 失败，无法定位包目录"; exit 1; }; \
	gofmt -w $$dirs

lint:
	golangci-lint run ./...

vet:
	$(GO) vet $(PKGS)

build:
	$(GO) build $(PKGS)

test:
	$(GO) test -timeout=$(TEST_TIMEOUT) -race -shuffle=on -count=1 -covermode=atomic -coverprofile=coverage.out $(PKGS)

# 读 test 产出的 coverage.out。单包覆盖率自己按语句数加权：go tool cover 只给
# 总覆盖率和每个函数的值，没有单包的加权结果。
cover:
	@if [ ! -f coverage.out ]; then echo "缺少 coverage.out，先运行 make test"; exit 1; fi
# 排除两类"单元口径看不见、但确实被执行"的代码：
#   storetest —— 测试契约包，语句由各实现的测试执行，自己却没有测试；
#   store/postgres —— 只在 integration 构建标签下编译，由 CI 的 Integration job 跑。
# 不排除的话，一个测试辅助包加一个集成实现就能把门槛拉低 7 个点。
	@total="$$(awk 'NR>1 && $$1 !~ /internal\/store\/(storetest|postgres)\// { total+=$$2; if ($$3+0 > 0) cov+=$$2 } END { if (total+0 == 0) { print "0.00" } else { printf "%.2f", 100*cov/total } }' coverage.out)"; \
	awk -v got="$$total" -v min="$(COVER_MIN)" 'BEGIN { if (got+0 < min+0) { printf "总覆盖率 %.2f%% < 门槛 %s%%\n", got, min; exit 1 } printf "总覆盖率 %.2f%%（门槛 %s%%）\n", got, min }'
	@rf="$$(awk '$$1 ~ /^simpleagent\/internal\/tool\/readfile\// { total+=$$2; if ($$3+0 > 0) cov+=$$2 } END { if (total+0 == 0) { print "0.00" } else { printf "%.2f", 100*cov/total } }' coverage.out)"; \
	awk -v got="$$rf" -v min="$(READFILE_MIN)" 'BEGIN { if (got+0 < min+0) { printf "readfile 覆盖率 %.2f%% < 门槛 %s%%\n", got, min; exit 1 } printf "readfile 覆盖率 %.2f%%（门槛 %s%%）\n", got, min }'

# 集成测试：需要 TEST_DATABASE_URL 指向一个可清空的 Postgres；
# 这些用例带 integration 构建标签，普通 make test 不会跑。
test-integration:
	$(GO) test -timeout=$(INTEGRATION_TIMEOUT) -race -count=1 -cover -tags=integration ./cmd/server/ ./internal/store/postgres/

# 发布产物：每个平台一个归档，内含 agent 与 server；不参与 make check
dist:
	@rm -rf dist && mkdir -p dist
	@for platform in $(PLATFORMS); do \
		os=$$(echo $$platform | cut -d/ -f1); \
		arch=$$(echo $$platform | cut -d/ -f2); \
		stage=$$(printf 'simpleagent_%s_%s_%s' "$(VERSION)" "$$os" "$$arch"); \
		mkdir -p dist/$$stage; \
		for cmd in $(COMMANDS); do \
			ext=""; [ "$$os" = windows ] && ext=".exe"; \
			GOOS=$$os GOARCH=$$arch CGO_ENABLED=0 $(GO) build -trimpath -ldflags "$(LDFLAGS)" \
				-o dist/$$stage/$$cmd$$ext ./cmd/$$cmd || exit 1; \
		done; \
		if [ "$$os" = windows ]; then \
			if command -v zip >/dev/null 2>&1; then \
				(cd dist && zip -qr $$stage.zip $$stage); \
			else \
				python3 -m zipfile -c dist/$$stage.zip dist/$$stage; \
			fi; \
		else \
			tar -czf dist/$$stage.tar.gz -C dist $$stage; \
		fi; \
		rm -rf dist/$$stage; \
	done
	@cd dist && if command -v sha256sum >/dev/null 2>&1; then \
		sha256sum *.tar.gz *.zip > checksums.txt; \
	else \
		shasum -a 256 *.tar.gz *.zip > checksums.txt; \
	fi
	@ls -1 dist

cross:
	GOOS=darwin  GOARCH=arm64 $(GO) build $(PKGS)
	GOOS=windows GOARCH=amd64 $(GO) build $(PKGS)