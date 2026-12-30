package docker

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os/exec"
	"sort"
	"strconv"
	"strings"
)

func command(ctx context.Context, out io.Writer, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.Stdout = out
	cmd.Stderr = out
	return cmd
}

func output(ctx context.Context, args ...string) (string, error) {
	var stdout, stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("docker %s: %w: %s", args[0], err, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimSpace(stdout.String()), nil
}

func Ping(ctx context.Context) error {
	_, err := output(ctx, "version", "--format", "{{.Server.Version}}")
	return err
}

func Build(ctx context.Context, out io.Writer, contextDir, dockerfile, tag string) error {
	args := []string{"build", "-t", tag}
	if dockerfile != "" {
		args = append(args, "-f", dockerfile)
	}
	args = append(args, contextDir)
	if err := command(ctx, out, args...).Run(); err != nil {
		return fmt.Errorf("docker build: %w", err)
	}
	return nil
}

type RunOptions struct {
	Name        string
	Image       string
	Port        int
	Env         map[string]string
	Labels      map[string]string
	Volumes     map[string]string
	Memory      string
	CPUs        string
	Network     string
	Alias       string
	PublishAddr string
	PublishPort int
	Cmd         []string
}

func Run(ctx context.Context, o RunOptions) (string, error) {
	args := []string{"run", "-d",
		"--name", o.Name,
		"--restart", "unless-stopped",
	}
	addr, hostPort := o.PublishAddr, ""
	if addr == "" {
		addr = "127.0.0.1"
	}
	if o.PublishPort > 0 {
		hostPort = strconv.Itoa(o.PublishPort)
	}
	args = append(args, "-p", fmt.Sprintf("%s:%s:%d", addr, hostPort, o.Port))
	if o.Alias != "" {
		args = append(args, "--network-alias", o.Alias)
	}
	for _, k := range sortedKeys(o.Labels) {
		args = append(args, "--label", k+"="+o.Labels[k])
	}
	for _, k := range sortedKeys(o.Env) {
		args = append(args, "-e", k+"="+o.Env[k])
	}
	if o.Memory != "" {
		args = append(args, "--memory", o.Memory)
	}
	if o.CPUs != "" {
		args = append(args, "--cpus", o.CPUs)
	}
	if o.Network != "" {
		args = append(args, "--network", o.Network)
	}
	for _, name := range sortedKeys(o.Volumes) {
		args = append(args, "-v", name+":"+o.Volumes[name])
	}
	args = append(args, o.Image)
	args = append(args, o.Cmd...)
	return output(ctx, args...)
}

func HostPort(ctx context.Context, container string, port int) (int, error) {
	out, err := output(ctx, "port", container, fmt.Sprintf("%d/tcp", port))
	if err != nil {
		return 0, err
	}
	line, _, _ := strings.Cut(out, "\n")
	i := strings.LastIndex(line, ":")
	if i < 0 {
		return 0, fmt.Errorf("saída inesperada de docker port: %q", out)
	}
	return strconv.Atoi(strings.TrimSpace(line[i+1:]))
}

func Running(ctx context.Context, container string) bool {
	out, err := output(ctx, "inspect", "-f", "{{.State.Running}}", container)
	return err == nil && out == "true"
}

func Crashed(ctx context.Context, container string) bool {
	out, err := output(ctx, "inspect", "-f", "{{.State.Running}} {{.State.Restarting}} {{.RestartCount}}", container)
	return err != nil || out != "true false 0"
}

func Start(ctx context.Context, container string) error {
	_, err := output(ctx, "start", container)
	return err
}

func Remove(ctx context.Context, container string) error {

	_, err := output(ctx, "rm", "-f", "-v", container)
	return err
}

func Stop(ctx context.Context, container string) error {
	_, err := output(ctx, "stop", container)
	return err
}

func VolumeCreate(ctx context.Context, name string, labels map[string]string) error {
	args := []string{"volume", "create"}
	for _, k := range sortedKeys(labels) {
		args = append(args, "--label", k+"="+labels[k])
	}
	_, err := output(ctx, append(args, name)...)
	return err
}

func VolumeRemove(ctx context.Context, name string) error {
	_, err := output(ctx, "volume", "rm", name)
	return err
}

const helperImage = "busybox:stable"

func SeedVolume(ctx context.Context, container, srcPath, volume string) (copied bool, err error) {
	first, err := output(ctx, "run", "--rm", "-v", volume+":/dst", helperImage, "sh", "-c", "ls -A /dst | head -n 1")
	if err != nil {
		return false, err
	}
	if first != "" {
		return false, nil
	}

	var cpErr, tarErr bytes.Buffer
	cp := exec.CommandContext(ctx, "docker", "cp", container+":"+srcPath+"/.", "-")
	cp.Stderr = &cpErr
	untar := exec.CommandContext(ctx, "docker", "run", "--rm", "-i", "-v", volume+":/dst", helperImage, "tar", "-xf", "-", "-C", "/dst")
	untar.Stderr = &tarErr
	pipe, err := cp.StdoutPipe()
	if err != nil {
		return false, err
	}
	untar.Stdin = pipe
	if err := untar.Start(); err != nil {
		return false, err
	}
	cpRunErr := cp.Run()
	untarRunErr := untar.Wait()
	if cpRunErr != nil {
		if strings.Contains(cpErr.String(), "Could not find the file") {
			return false, nil
		}
		return false, fmt.Errorf("copiando %s do container: %w: %s", srcPath, cpRunErr, strings.TrimSpace(cpErr.String()))
	}
	if untarRunErr != nil {
		return false, fmt.Errorf("gravando no volume %s: %w: %s", volume, untarRunErr, strings.TrimSpace(tarErr.String()))
	}
	return true, nil
}

func ImageVolumes(ctx context.Context, image string) []string {
	out, err := output(ctx, "image", "inspect", "-f", "{{range $path, $v := .Config.Volumes}}{{println $path}}{{end}}", image)
	if err != nil {
		return nil
	}
	return strings.Fields(out)
}

func Exec(ctx context.Context, container string, stdin io.Reader, stdout io.Writer, args ...string) error {
	full := []string{"exec"}
	if stdin != nil {
		full = append(full, "-i")
	}
	var stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, "docker", append(append(full, container), args...)...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(stderr.String()))
	}
	return nil
}

func VolumeTar(ctx context.Context, volume string, w io.Writer) error {
	var stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, "docker", "run", "--rm", "-v", volume+":/src:ro", helperImage, "tar", "-czf", "-", "-C", "/src", ".")
	cmd.Stdout, cmd.Stderr = w, &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("lendo o volume %s: %w: %s", volume, err, strings.TrimSpace(stderr.String()))
	}
	return nil
}

func VolumeUntar(ctx context.Context, volume string, r io.Reader) error {
	var stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, "docker", "run", "--rm", "-i", "-v", volume+":/dst", helperImage, "sh", "-c",
		"find /dst -mindepth 1 -maxdepth 1 -exec rm -rf {} + && tar -xzf - -C /dst")
	cmd.Stdin, cmd.Stderr = r, &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("gravando no volume %s: %w: %s", volume, err, strings.TrimSpace(stderr.String()))
	}
	return nil
}

func NetworkEnsure(ctx context.Context, name string) error {
	if _, err := output(ctx, "network", "inspect", "-f", "{{.Name}}", name); err == nil {
		return nil
	}
	_, err := output(ctx, "network", "create", "--label", "minipaas.network=1", name)
	return err
}

type Published struct {
	Container string
	Address   string
	HostPort  int
	Target    string
}

func PublishedPorts(ctx context.Context) ([]Published, error) {
	out, err := output(ctx, "ps", "--format", "{{.Names}}\t{{.Ports}}")
	if err != nil {
		return nil, err
	}
	var list []Published
	for _, line := range strings.Split(out, "\n") {
		name, ports, ok := strings.Cut(line, "\t")
		if !ok {
			continue
		}
		for _, entry := range strings.Split(ports, ",") {
			host, target, ok := strings.Cut(strings.TrimSpace(entry), "->")
			if !ok {
				continue
			}
			i := strings.LastIndex(host, ":")
			if i < 0 {
				continue
			}
			port, err := strconv.Atoi(host[i+1:])
			if err != nil {
				continue
			}
			list = append(list, Published{Container: name, Address: strings.Trim(host[:i], "[]"), HostPort: port, Target: target})
		}
	}
	return list, nil
}

func RemoveImage(ctx context.Context, image string) error {
	_, err := output(ctx, "image", "rm", image)
	return err
}

func Logs(ctx context.Context, out io.Writer, container string, tail int, follow bool) error {
	args := []string{"logs", "--tail", strconv.Itoa(tail)}
	if follow {
		args = append(args, "-f")
	}
	return command(ctx, out, append(args, container)...).Run()
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
