package app

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"jevrouting/internal/testutil"
)

func readRepoFile(t *testing.T, rel ...string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(append([]string{testutil.RepoRoot()}, rel...)...))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func submatch(t *testing.T, what, text, pattern string) string {
	t.Helper()
	m := regexp.MustCompile(pattern).FindStringSubmatch(text)
	if m == nil {
		t.Fatalf("%s: pattern %q not found; update this test together with the file it reads", what, pattern)
	}
	return m[1]
}

// TestContainerBuildMatchesTheLocalToolchain：镜像用的 Go 版本、构建标签必须与本机路径一致，
// 否则两条路径构建出的是不同的东西。版本分别写在 Dockerfile、go.mod、versions.env 和 lib.sh 里，这里把它们对上。
func TestContainerBuildMatchesTheLocalToolchain(t *testing.T) {
	dockerfile := readRepoFile(t, "Dockerfile")
	imageGo := submatch(t, "Dockerfile", dockerfile, `(?m)^ARG GO_IMAGE=golang:([0-9.]+)-[a-z]+@sha256:[0-9a-f]{64}$`)
	submatch(t, "Dockerfile", dockerfile, `(?m)^ARG RUNTIME_IMAGE=(debian:[a-z]+-slim)@sha256:[0-9a-f]{64}$`)
	pinned := submatch(t, "versions.env", readRepoFile(t, "scripts", "devenv", "versions.env"), `(?m)^GO_VERSION="([0-9.]+)"$`)
	module := submatch(t, "go.mod", readRepoFile(t, "go.mod"), `(?m)^go ([0-9.]+)$`)
	if imageGo != pinned || imageGo != module {
		t.Fatalf("Go versions differ: Dockerfile %s, scripts/devenv/versions.env %s, go.mod %s", imageGo, pinned, module)
	}
	localTags := submatch(t, "lib.sh", readRepoFile(t, "scripts", "dev", "lib.sh"), `JEV_GO_TAGS="\$\{JEV_GO_TAGS:-([a-z_ ]+)\}"`)
	commands := 0
	for _, line := range strings.Split(dockerfile, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "#") {
			continue // 注释里提到的命令不算
		}
		for _, m := range regexp.MustCompile(`go (?:build|vet|test) .*`).FindAllString(line, -1) {
			commands++
			if !strings.Contains(m, "-tags "+localTags+" ") {
				t.Fatalf("Dockerfile runs %q without the local build tags %q", m, localTags)
			}
		}
	}
	if commands == 0 {
		t.Fatal("no go build, vet or test command found in the Dockerfile; update this test together with the file")
	}
}

// TestMockProviderStaysOnLoopbackWithoutSecrets：mock provider 的地址写在三处（模型注册表、up.sh、容器入口脚本），
// 必须一致；它必须在回环地址上（上游的 SSRF 保护不允许私有网段的 provider 地址）；容器入口脚本必须在读入密钥
// 之前、用清空的环境启动它。容器里的实际效果由 scripts/dev/docker-e2e.sh 核对，这里防的是三处写法走样。
func TestMockProviderStaysOnLoopbackWithoutSecrets(t *testing.T) {
	registry := submatch(t, "models.yaml", readRepoFile(t, "config", "models.yaml"), `(?m)^  - name: mockllm\n(?:    .*\n)*?    base_url: http://([0-9.]+:[0-9]+)\n`)
	local := submatch(t, "up.sh", readRepoFile(t, "scripts", "dev", "up.sh"), `(?m)^MOCK_ADDR="([0-9.]+:[0-9]+)"$`)
	entrypoint := readRepoFile(t, "docker", "entrypoint.sh")
	container := submatch(t, "entrypoint.sh", entrypoint, `(?m)^\s+env -i PATH="\$PATH" mockllm -addr ([0-9.]+:[0-9]+) &$`)
	if registry != local || registry != container || !strings.HasPrefix(registry, "127.0.0.1:") {
		t.Fatalf("mock provider address differs or is not loopback: models.yaml %s, up.sh %s, entrypoint.sh %s", registry, local, container)
	}
	start := strings.Index(entrypoint, "mockllm -addr")
	secrets := strings.Index(entrypoint, `. "$DATA/secrets.env"`)
	if secrets < 0 || start > secrets {
		t.Fatal("docker/entrypoint.sh must start the mock provider before it sources secrets.env")
	}
}

// TestComposeKeepsTheLocalSafetyDefaults：compose 文件必须保持两条约束。
// 一是端口只发布到本机回环地址（本期没有 TLS，Key 与 token 走明文 HTTP）；
// 二是停止时留给网关的时间不少于它自己的关闭预算，否则兜底收尾会被强杀打断。
func TestComposeKeepsTheLocalSafetyDefaults(t *testing.T) {
	compose := readRepoFile(t, "compose.yaml")
	ports := regexp.MustCompile(`(?m)^\s+- "([^"]+:8080)"\s*$`).FindAllStringSubmatch(compose, -1)
	if len(ports) != 1 || !strings.HasPrefix(ports[0][1], "127.0.0.1:") {
		t.Fatalf("compose.yaml must publish port 8080 exactly once and only on 127.0.0.1, got %v", ports)
	}
	grace, err := time.ParseDuration(submatch(t, "compose.yaml", compose, `(?m)^\s+stop_grace_period: ([0-9a-z]+)\s*$`))
	if err != nil {
		t.Fatal(err)
	}
	const margin = 3 * time.Second // 与 TestShutdownBudgetFitsTheKillDeadline 相同的余量
	if budget := shutdownBackstop + forcedDrainLimit + margin; budget > grace {
		t.Fatalf("shutdownBackstop + forcedDrainLimit + %s = %s exceeds stop_grace_period %s in compose.yaml", margin, budget, grace)
	}
}

// TestContainerHealthAndRestart：容器健康检查用就绪检查（机器人停了也算不健康），compose 意外退出后自动拉起；
// 精简镜像没有系统时区数据库，企业时区靠二进制内嵌的 time/tzdata 解析。
func TestContainerHealthAndRestart(t *testing.T) {
	health := submatch(t, "Dockerfile", readRepoFile(t, "Dockerfile"), `(?m)^\s+CMD curl -fsS (http://127\.0\.0\.1:8080/jev/[a-z]+) \|\| exit 1$`)
	if health != "http://127.0.0.1:8080/jev/readyz" {
		t.Fatalf("the container health check must probe /jev/readyz, got %s", health)
	}
	if !regexp.MustCompile(`(?m)^\s+restart: unless-stopped\s*$`).MatchString(readRepoFile(t, "compose.yaml")) {
		t.Fatal("compose.yaml must set restart: unless-stopped")
	}
	if !strings.Contains(readRepoFile(t, "internal", "config", "config.go"), `_ "time/tzdata"`) {
		t.Fatal("internal/config must embed time/tzdata so org.timezone resolves in slim images")
	}
}

// TestDockerignoreExcludesRuntimeSecrets：镜像构建上下文必须排除运行态秘密、备份与本地会话导出，防止被 COPY . . 打入镜像层。
func TestDockerignoreExcludesRuntimeSecrets(t *testing.T) {
	di := readRepoFile(t, ".dockerignore")
	for _, pat := range []string{"data", "secrets.env", "*secrets*", "*.bak", ".handoff", ".devenv", ".env", "config/*.local.yaml", "config/cloud/*.local.yaml"} {
		found := false
		for _, line := range strings.Split(di, "\n") {
			if strings.TrimSpace(line) == pat {
				found = true
				break
			}
		}
		if !found {
			t.Errorf(".dockerignore must exclude %q to avoid packaging runtime secrets", pat)
		}
	}
}

// TestScriptsDoNotHideFailures：macOS 自带的 bash 3.2 在设置了 EXIT trap 时，set -u 触发的“unbound variable”
// 会让脚本以 0 退出（trap 里的 $? 也是 0），失败的验收会被当成通过。因此：
//  1. 带 EXIT trap 的脚本必须有完成标记（最后一步置 1，trap 没看到就以非零退出）；
//  2. 变量后面紧跟非 ASCII 字符时必须写成 ${var}：某些 locale 下 bash 会把多字节字符的首字节当成变量名的一部分。
func TestScriptsDoNotHideFailures(t *testing.T) {
	trap := regexp.MustCompile(`(?m)^\s*trap .*EXIT\s*$`)
	flagSet := regexp.MustCompile(`(?m)^\s*([A-Z0-9_]+_DONE)=1\s*$`)
	unbraced := regexp.MustCompile(`\$[A-Za-z_][A-Za-z0-9_]*[^\x00-\x7F]`)
	var scripts []string
	for _, dir := range []string{filepath.Join("scripts", "dev"), filepath.Join("scripts", "devenv"), "docker"} {
		entries, err := os.ReadDir(filepath.Join(testutil.RepoRoot(), dir))
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			if !e.IsDir() && (strings.HasSuffix(e.Name(), ".sh") || dir == "docker") {
				scripts = append(scripts, filepath.Join(dir, e.Name()))
			}
		}
	}
	checked := 0
	for _, rel := range scripts {
		text := readRepoFile(t, rel)
		for i, line := range strings.Split(text, "\n") {
			if strings.HasPrefix(strings.TrimSpace(line), "#") {
				continue
			}
			if m := unbraced.FindString(line); m != "" {
				t.Errorf("%s:%d: write %q with braces (${...}) before non-ASCII text", rel, i+1, m)
			}
		}
		if !trap.MatchString(text) {
			continue
		}
		checked++
		m := flagSet.FindStringSubmatch(text)
		if m == nil {
			t.Errorf("%s sets an EXIT trap but has no completion flag (NAME_DONE=1 as the last step)", rel)
			continue
		}
		for _, tr := range trap.FindAllString(text, -1) {
			if !strings.Contains(tr, m[1]) && !strings.Contains(tr, "finish") {
				t.Errorf("%s: the EXIT trap %q does not check %s", rel, strings.TrimSpace(tr), m[1])
			}
		}
	}
	if checked < 4 {
		t.Fatalf("expected at least 4 scripts with EXIT traps (e2e, e2e-full, eval, docker-e2e), checked %d", checked)
	}
}

// TestEnsureSecretsOnlyAppendsAndNeverPrints：密钥文件由 up.sh 与容器入口共用的脚本生成。
// 它必须把权限固定为 0600、只追加缺失的条目、不改动已有的值，并且不向输出打印任何取值。
func TestEnsureSecretsOnlyAppendsAndNeverPrints(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(testutil.RepoRoot(), "scripts", "dev", "ensure-secrets.sh")
	secrets := filepath.Join(dir, "secrets.env")
	principals := filepath.Join(dir, "principals.tsv")
	// 假的 jevctl：按真实命令的输出格式（制表符分隔，第四列是环境变量名）打印人员。
	fake := filepath.Join(dir, "jevctl")
	if err := os.WriteFile(fake, []byte("#!/usr/bin/env bash\n[[ \"$1\" == principals && \"$2\" == -config ]] || exit 9\ncat \""+principals+"\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	run := func(lines string) string {
		t.Helper()
		if err := os.WriteFile(principals, []byte(lines), 0o600); err != nil {
			t.Fatal(err)
		}
		out, err := exec.Command("bash", script, secrets, fake, "unused.yaml").CombinedOutput()
		if err != nil {
			t.Fatalf("ensure-secrets.sh: %v\n%s", err, out)
		}
		return string(out)
	}
	read := func() map[string]string {
		t.Helper()
		info, err := os.Stat(secrets)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("secrets file mode = %o, want 600", info.Mode().Perm())
		}
		data, err := os.ReadFile(secrets)
		if err != nil {
			t.Fatal(err)
		}
		kv := map[string]string{}
		for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
			k, v, ok := strings.Cut(line, "=")
			if !ok || kv[k] != "" {
				t.Fatalf("malformed or duplicate line for %q", k)
			}
			kv[k] = v
		}
		return kv
	}

	// 文件已经存在且权限过宽（例如被手工创建过）：脚本必须把它收紧，而不是只在新建时才是 0600。
	if err := os.WriteFile(secrets, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(secrets, 0o644); err != nil {
		t.Fatal(err)
	}
	out := run("alice\temployee\tplatform\tJEV_TOKEN_ALICE\nbob\tdept_head\tplatform\tJEV_TOKEN_BOB\n")
	first := read()
	want := []string{"JEV_BIFROST_ADMIN_USER", "JEV_BIFROST_ADMIN_PASSWORD", "JEV_BIFROST_ENCRYPTION_KEY", "JEV_TOKEN_ALICE", "JEV_TOKEN_BOB"}
	if len(first) != len(want) {
		t.Fatalf("got %d entries, want %d", len(first), len(want))
	}
	hex64 := regexp.MustCompile(`^[0-9a-f]{64}$`)
	for _, k := range want {
		v := first[k]
		if k == "JEV_BIFROST_ADMIN_USER" {
			if v != "jev-admin" {
				t.Fatalf("%s = %q", k, v)
			}
			continue
		}
		if !hex64.MatchString(v) {
			t.Fatalf("%s is not 32 random bytes in hex", k)
		}
		if strings.Contains(out, v) {
			t.Fatalf("the script printed the value of %s", k)
		}
	}
	if first["JEV_TOKEN_ALICE"] == first["JEV_TOKEN_BOB"] {
		t.Fatal("two principals got the same token")
	}

	// 再跑一次并多出一个人员：只追加新条目，已有的行逐字节不变。
	before, _ := os.ReadFile(secrets)
	out = run("alice\temployee\tplatform\tJEV_TOKEN_ALICE\nbob\tdept_head\tplatform\tJEV_TOKEN_BOB\ncarol\temployee\tresearch\tJEV_TOKEN_CAROL\n")
	after, _ := os.ReadFile(secrets)
	if !bytes.HasPrefix(after, before) {
		t.Fatal("existing entries changed on the second run")
	}
	second := read()
	if len(second) != len(want)+1 || !hex64.MatchString(second["JEV_TOKEN_CAROL"]) {
		t.Fatalf("the new principal's token was not appended: %d entries", len(second))
	}
	for k, v := range second {
		if k != "JEV_BIFROST_ADMIN_USER" && strings.Contains(out, v) {
			t.Fatalf("the second run printed the value of %s", k)
		}
	}
}
