package sandbox

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The hardened flag set must ENFORCE the security posture and, just as
// importantly, must never contain a host-exposing flag — the absence is the
// guarantee. This test pins both directions.
func TestHardenedArgsPosture(t *testing.T) {
	joined := strings.Join(HardenedArgs("c", "h", "", DefaultLimits(), NetFull), " ")

	mustHave := []string{
		"--security-opt no-new-privileges=false",
		"--cap-drop SYS_ADMIN", "--cap-drop SYS_MODULE", "--cap-drop SYS_PTRACE",
		"--cap-drop NET_RAW", "--pids-limit 512", "--memory 3g", "--cpus 2",
	}
	for _, s := range mustHave {
		if !strings.Contains(joined, s) {
			t.Errorf("hardened args missing %q; got: %s", s, joined)
		}
	}
	// Host-exposing flags must NEVER appear.
	mustNotHave := []string{
		"--privileged", "--pid=host", "--pid host", "--network=host",
		"--network host", "--ipc=host", "docker.sock", "seccomp=unconfined",
		"apparmor=unconfined", "cap-add ALL",
	}
	for _, s := range mustNotHave {
		if strings.Contains(joined, s) {
			t.Errorf("hardened args must NOT contain %q; got: %s", s, joined)
		}
	}
	// memory-swap == memory ⇒ no swap headroom.
	if !strings.Contains(joined, "--memory-swap 3g") {
		t.Error("swap must be pinned to the memory limit")
	}
}

// Persistent envs get a named /work volume; ephemeral envs get a tmpfs and no
// bind at all.
func TestWorkVolumeVsTmpfs(t *testing.T) {
	persist := strings.Join(HardenedArgs("c", "h", VolumeName("dev"), DefaultLimits(), NetFull), " ")
	if !strings.Contains(persist, "-v oa-sbx-dev-work:/work") {
		t.Errorf("persistent env must bind its named volume, got: %s", persist)
	}
	ephemeral := strings.Join(HardenedArgs("c", "h", "", DefaultLimits(), NetFull), " ")
	if strings.Contains(ephemeral, "-v ") {
		t.Errorf("ephemeral env must not bind any volume, got: %s", ephemeral)
	}
	if !strings.Contains(ephemeral, "--tmpfs /work") {
		t.Errorf("ephemeral env must tmpfs /work, got: %s", ephemeral)
	}
}

func TestEnvNaming(t *testing.T) {
	for _, ok := range []string{"dev", "test-1", "a", "ci_run", "x2"} {
		if !ValidEnvName(ok) {
			t.Errorf("%q should be a valid env name", ok)
		}
	}
	for _, bad := range []string{"", "-x", "UP", "a b", "a;rm", "../e", strings.Repeat("x", 40)} {
		if ValidEnvName(bad) {
			t.Errorf("%q must be rejected (injection/format safety)", bad)
		}
	}
	if ContainerName("dev") != "oa-sbx-dev" || VolumeName("dev") != "oa-sbx-dev-work" {
		t.Error("name derivation drift")
	}
	if EnvFromContainer("oa-sbx-ci") != "ci" {
		t.Error("EnvFromContainer must invert ContainerName")
	}
	// Foreign containers (no oa-sbx- prefix) must yield "", not the input, so
	// `sandbox ls` cannot report unrelated docker containers as environments.
	for _, foreign := range []string{"", "dev", "xoa-sbx-dev", "oa-sbx_dev", "oa-sbxx", "redis"} {
		if got := EnvFromContainer(foreign); got != "" {
			t.Errorf("EnvFromContainer(%q) = %q, want \"\"", foreign, got)
		}
	}
}

// Distinct environments must map to distinct containers AND distinct /work
// volumes — the isolation-between-sessions invariant.
func TestEnvIsolation(t *testing.T) {
	a, err := RunSpec{Env: "alpha", Persist: true, Limits: DefaultLimits()}.RunArgs()
	if err != nil {
		t.Fatal(err)
	}
	b, err := RunSpec{Env: "beta", Persist: true, Limits: DefaultLimits()}.RunArgs()
	if err != nil {
		t.Fatal(err)
	}
	ja, jb := strings.Join(a, " "), strings.Join(b, " ")
	if !strings.Contains(ja, "oa-sbx-alpha") || !strings.Contains(ja, "oa-sbx-alpha-work") {
		t.Error("alpha env not wired to its own container/volume")
	}
	if strings.Contains(ja, "beta") || strings.Contains(jb, "alpha") {
		t.Error("environments must not reference each other")
	}
	// The image is always the last arg before any inner command.
	if !strings.Contains(ja, Image) {
		t.Error("run args must target the sandbox image")
	}
}

func TestRunArgsCmdVsInteractive(t *testing.T) {
	oneShot, err := RunSpec{Env: "e", Cmd: []string{"open-agent", "code", "x"}, Limits: DefaultLimits()}.RunArgs()
	if err != nil {
		t.Fatal(err)
	}
	js := strings.Join(oneShot, " ")
	if strings.Contains(js, "-it ") {
		t.Error("a one-shot command run must not allocate a TTY")
	}
	if !strings.HasSuffix(js, `-lc open-agent code x`) {
		t.Errorf("inner command must be passed via -lc, got: %s", js)
	}
	shell, err := RunSpec{Env: "e", Interactive: true, Limits: DefaultLimits()}.RunArgs()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(shell, " "), " -it ") {
		t.Error("an interactive shell must allocate a TTY")
	}
}

// Network modes: none → --network none; https → NET_ADMIN added for the egress
// firewall + the lockdown entrypoint prefixed; full → neither.
func TestNetworkModes(t *testing.T) {
	noneArgs, err := RunSpec{Env: "e", Network: NetNone, Limits: DefaultLimits()}.RunArgs()
	if err != nil {
		t.Fatal(err)
	}
	none := strings.Join(noneArgs, " ")
	if !strings.Contains(none, "--network none") {
		t.Errorf("none mode must go offline, got: %s", none)
	}

	https, err := RunSpec{Env: "e", Network: NetHTTPS, Cmd: []string{"open-agent", "code", "x"}, Limits: DefaultLimits()}.RunArgs()
	if err != nil {
		t.Fatal(err)
	}
	jh := strings.Join(https, " ")
	if !strings.Contains(jh, "--cap-add NET_ADMIN") {
		t.Errorf("https mode needs NET_ADMIN for the in-namespace firewall, got: %s", jh)
	}
	if !strings.Contains(jh, "oa-lockdown") {
		t.Errorf("https mode must install the egress firewall before the command, got: %s", jh)
	}
	// Fail-closed: lockdown must contain exit 97 and must NOT contain || true
	if !strings.Contains(jh, "exit 97") {
		t.Errorf("https mode must fail-closed with exit 97 on lockdown failure, got: %s", jh)
	}
	if strings.Contains(jh, "|| true") {
		t.Errorf("https mode must NOT use fail-open '|| true', got: %s", jh)
	}
	// The firewall must run BEFORE the agent command.
	if strings.Index(jh, "oa-lockdown") > strings.Index(jh, "open-agent code x") {
		t.Error("lockdown must precede the inner command")
	}

	fullArgs, err := RunSpec{Env: "e", Network: NetFull, Limits: DefaultLimits()}.RunArgs()
	if err != nil {
		t.Fatal(err)
	}
	full := strings.Join(fullArgs, " ")
	if strings.Contains(full, "--network none") || strings.Contains(full, "NET_ADMIN") {
		t.Errorf("full mode must not restrict the network, got: %s", full)
	}
	if !KnownNetwork(NetFull) || !KnownNetwork(NetNone) || !KnownNetwork(NetHTTPS) || KnownNetwork("bogus") {
		t.Error("KnownNetwork validation drift")
	}
}

// A persistent env routes HOME to /work so the agent's ratings/telemetry/memory
// accumulate in the volume (warm-up across sessions); ephemeral does not.
func TestPersistentHomeState(t *testing.T) {
	persistArgs, err := RunSpec{Env: "e", Persist: true, Limits: DefaultLimits()}.RunArgs()
	if err != nil {
		t.Fatal(err)
	}
	persist := strings.Join(persistArgs, " ")
	if !strings.Contains(persist, "-e HOME=/work") {
		t.Errorf("persistent env must put agent state on the volume via HOME=/work, got: %s", persist)
	}
	ephemeralArgs, err := RunSpec{Env: "e", Persist: false, Limits: DefaultLimits()}.RunArgs()
	if err != nil {
		t.Fatal(err)
	}
	ephemeral := strings.Join(ephemeralArgs, " ")
	if strings.Contains(ephemeral, "HOME=/work") {
		t.Errorf("ephemeral env must not persist state, got: %s", ephemeral)
	}
}

// A typo in the network posture must NOT silently degrade to unrestricted
// default-bridge networking. Every unrecognized Network value is rejected
// outright, for both the argv builder and the run path.
func TestUnknownNetworkRejected(t *testing.T) {
	for _, bad := range []Network{"htps", "NONE", "https ", "full ", "n", "off"} {
		spec := RunSpec{Env: "e", Network: bad, Limits: DefaultLimits(),
			Cmd: []string{"open-agent", "code", "x"}}
		args, err := spec.RunArgs()
		if err == nil {
			t.Errorf("network %q must be rejected, got args: %v", bad, args)
		}
		if args != nil {
			t.Errorf("network %q: rejected spec must not yield a runnable argv, got: %v", bad, args)
		}
		if err := spec.Run(context.Background()); err == nil {
			t.Errorf("network %q must fail Run before invoking docker", bad)
		}
	}
	// The empty value keeps its documented default (NetFull) and still builds.
	if _, err := (RunSpec{Env: "e", Limits: DefaultLimits()}).RunArgs(); err != nil {
		t.Errorf("empty network must default to full, got error: %v", err)
	}
}

// The HTTPS firewall must not be IPv4-only: with IPv6 enabled on the Docker
// network, egress would otherwise escape the policy entirely. The script must
// install the identical DROP-by-default policy via ip6tables, and fail closed
// when IPv6 is present but ip6tables cannot be used.
func TestLockdownScriptCoversIPv6(t *testing.T) {
	for _, want := range []string{
		"ip6tables -F OUTPUT",
		"ip6tables -P OUTPUT DROP",
		"ip6tables -A OUTPUT -p tcp --dport 443 -j ACCEPT",
		"ip6tables -A OUTPUT -p udp --dport 53 -j ACCEPT",
		"ip6tables -A OUTPUT -p tcp --dport 53 -j ACCEPT",
		"ip6tables -A OUTPUT -o lo -j ACCEPT",
		"ip6tables -A OUTPUT -m state --state ESTABLISHED,RELATED -j ACCEPT",
		"command -v ip6tables",
		"/proc/net/if_inet6",
	} {
		if !strings.Contains(lockdownScript, want) {
			t.Errorf("lockdown script lacks IPv6 rule %q", want)
		}
	}
}

// TestLockdownScriptAppliesBothFamilies executes the script against fake
// iptables/ip6tables binaries that log their argv, proving that the IPv6 rules
// are actually installed (not merely present as text) and that the IPv6 block
// is skipped when the container has no IPv6 stack.
func TestLockdownScriptAppliesBothFamilies(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash not available")
	}
	dir := t.TempDir()

	// writeBins creates a bin dir holding fake iptables (and ip6tables when
	// withIP6tables) implementations that record the program name + args.
	writeBins := func(withIP6tables bool) string {
		bin := filepath.Join(dir, fmt.Sprintf("bin-%v", withIP6tables))
		if err := os.MkdirAll(bin, 0o755); err != nil {
			t.Fatal(err)
		}
		progs := []string{"iptables"}
		if withIP6tables {
			progs = append(progs, "ip6tables")
		}
		for _, prog := range progs {
			body := "#!/bin/bash\necho \"" + prog + " $*\" >> \"$LOGFILE\"\n"
			if err := os.WriteFile(filepath.Join(bin, prog), []byte(body), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		return bin
	}

	run := func(ipv6Present bool, withIP6tables bool) (string, error) {
		log := filepath.Join(dir, "log")
		_ = os.Remove(log)
		// A private copy of the script whose IPv6 probe points at a temp file, so
		// the test does not depend on the host's own IPv6 configuration.
		probe := filepath.Join(dir, "if_inet6")
		contents := ""
		if ipv6Present {
			contents = "20010db8000000000000000000000002 02 40 00 80 eth0\n"
		}
		if err := os.WriteFile(probe, []byte(contents), 0o644); err != nil {
			t.Fatal(err)
		}
		script := strings.ReplaceAll(lockdownScript, "/proc/net/if_inet6", probe)
		path := filepath.Join(dir, "oa-lockdown")
		if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(bash, path)
		cmd.Env = []string{"PATH=" + writeBins(withIP6tables), "LOGFILE=" + log}
		err := cmd.Run()
		out, _ := os.ReadFile(log)
		return string(out), err
	}

	// IPv6 present: both families get the full policy.
	log, err := run(true, true)
	if err != nil {
		t.Fatalf("lockdown with IPv6 present failed: %v\n%s", err, log)
	}
	for _, want := range []string{
		"iptables -P OUTPUT DROP",
		"iptables -A OUTPUT -p tcp --dport 443 -j ACCEPT",
		"ip6tables -P OUTPUT DROP",
		"ip6tables -A OUTPUT -p udp --dport 53 -j ACCEPT",
		"ip6tables -A OUTPUT -p tcp --dport 443 -j ACCEPT",
	} {
		if !strings.Contains(log, want) {
			t.Errorf("expected applied rule %q, log:\n%s", want, log)
		}
	}

	// No IPv6 stack: the IPv6 block is skipped, IPv4 policy still applied.
	log, err = run(false, true)
	if err != nil {
		t.Fatalf("lockdown without IPv6 failed: %v\n%s", err, log)
	}
	if strings.Contains(log, "ip6tables") {
		t.Errorf("ip6tables must not run when IPv6 is absent, log:\n%s", log)
	}
	if !strings.Contains(log, "iptables -P OUTPUT DROP") {
		t.Errorf("IPv4 policy must still apply, log:\n%s", log)
	}

	// IPv6 present but ip6tables missing: fail closed.
	if log, err := run(true, false); err == nil {
		t.Errorf("lockdown must fail when IPv6 is enabled but ip6tables is missing, log:\n%s", log)
	}
}
