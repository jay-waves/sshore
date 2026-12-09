package main

import (
	"context"
	"fmt"
	"math"
	"os"
	"runtime"
	"strings"
	"time"

	sshio "github.com/jay-waves/sshore/internal/ssh"
	"github.com/jay-waves/sshore/internal/termui"
	"github.com/jay-waves/sshore/internal/wsl"
	"github.com/shirou/gopsutil/v4/cpu"
	"github.com/shirou/gopsutil/v4/host"
	"github.com/shirou/gopsutil/v4/load"
	"github.com/shirou/gopsutil/v4/mem"
)

type hostStats struct {
	Hostname      string      `json:"hostname"`
	OS            string      `json:"os"`
	Arch          string      `json:"arch"`
	Uptime        uint64      `json:"uptime"`
	Cores         int         `json:"cores"`
	LoadAvailable bool        `json:"load_available"`
	CPUPercent    float64     `json:"cpu_percent"`
	Load1         float64     `json:"load1"`
	Load5         float64     `json:"load5"`
	Load15        float64     `json:"load15"`
	Memory        statsMemory `json:"memory"`
	Swap          statsMemory `json:"swap"`
}

type statsMemory struct {
	Used  uint64 `json:"used"`
	Total uint64 `json:"total"`
}

func collectHostStats(ctx context.Context) (hostStats, error) {
	var result hostStats
	result.Hostname = localHostname()
	if info, err := host.InfoWithContext(ctx); err == nil {
		result.OS = strings.TrimSpace(info.Platform + " " + info.PlatformVersion)
		result.Arch = runtime.GOARCH
		result.Uptime = info.Uptime
	}
	if result.Arch == "" {
		result.Arch = runtime.GOARCH
	}
	if result.Uptime == 0 {
		result.Uptime, _ = host.BootTimeWithContext(ctx)
		if result.Uptime > 0 {
			result.Uptime = uint64(time.Now().Unix()) - result.Uptime
		}
	}
	result.Cores, _ = cpu.CountsWithContext(ctx, true)
	if avg, err := load.AvgWithContext(ctx); err == nil && runtime.GOOS != "windows" {
		result.Load1, result.Load5, result.Load15 = avg.Load1, avg.Load5, avg.Load15
		result.LoadAvailable = true
	}
	if percentages, err := cpu.PercentWithContext(ctx, 200*time.Millisecond, false); err == nil && len(percentages) != 0 {
		result.CPUPercent = percentages[0]
	}
	vm, err := mem.VirtualMemoryWithContext(ctx)
	if err != nil {
		return result, err
	}
	result.Memory = statsMemory{vm.Used, vm.Total}
	if sw, err := mem.SwapMemoryWithContext(ctx); err == nil {
		result.Swap = statsMemory{sw.Used, sw.Total}
	}
	return result, nil
}

func readHostStats(ctx context.Context, name string, sshArgs []string) (hostStats, error) {
	if name == "" {
		debugf("collecting local host statistics")
		return collectHostStats(ctx)
	}
	debugf("collecting host statistics: target=%s", name)
	stream, err := startDestinationService(ctx, name, sshArgs, remoteServiceRequest{Operation: "stats"})
	if err != nil {
		return hostStats{}, err
	}
	defer stream.CloseAndWait()
	var result hostStats
	if err := readControlJSON(stream, &result); err != nil {
		return hostStats{}, err
	}
	return result, stream.Wait()
}

func runStats(a cliArguments) (int, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	hostLabel := ""
	sshAddress := "local"
	if target := a.operand(0); target != "" {
		hostLabel = target
		if registeredWSL(target) {
			sshAddress = wsl.TargetAddress(ctx, target)
		} else {
			destination, err := sshio.ResolveDestination(ctx, sshio.Options{Host: target, Args: a.ssh})
			if err != nil {
				return 1, err
			}
			sshAddress = destination.Host
			if destination.User != "" {
				sshAddress = destination.User + "@" + sshAddress
			}
		}
	}
	s, err := readHostStats(ctx, a.operand(0), a.ssh)
	if err != nil {
		return 1, err
	}
	color := termui.ColorEnabled(os.Stdout)
	label := func(v string) string { return termui.Render(color, termui.Accent, v) }
	var out strings.Builder
	if hostLabel == "" {
		hostLabel = s.Hostname
	}
	fmt.Fprintf(&out, "%s  %s\n", cleanText(hostLabel), cleanText(sshAddress))
	fmt.Fprintf(&out, "%s  %s  %s  %s\n", label("OS"), cleanText(s.OS), label("CPU_ARCH"), cleanText(s.Arch))
	fmt.Fprintf(&out, "%s  %s\n", label("UP"), formatUptime(s.Uptime))
	fmt.Fprintf(&out, "%s  %.0f%% · %d cores", label("CPU"), math.Max(0, math.Min(100, s.CPUPercent)), s.Cores)
	if s.LoadAvailable {
		fmt.Fprintf(&out, " · load %.2f / %.2f / %.2f", s.Load1, s.Load5, s.Load15)
	}
	fmt.Fprintln(&out)
	fmt.Fprintf(&out, "%s  %s / %s GiB", label("MEM"), gib(s.Memory.Used), gib(s.Memory.Total))
	if s.Swap.Total > 0 {
		fmt.Fprintf(&out, " · %s  %s / %s GiB", label("SWAP"), gib(s.Swap.Used), gib(s.Swap.Total))
	}
	_, err = fmt.Fprint(os.Stdout, out.String())
	return 0, err
}

func gib(n uint64) string { return fmt.Sprintf("%.1f", float64(n)/(1<<30)) }
func formatUptime(seconds uint64) string {
	d := time.Duration(seconds) * time.Second
	days := int(d / (24 * time.Hour))
	d %= 24 * time.Hour
	if days > 0 {
		return fmt.Sprintf("%dd %02d:%02d", days, int(d/time.Hour), int(d/time.Minute)%60)
	}
	return fmt.Sprintf("%02d:%02d", int(d/time.Hour), int(d/time.Minute)%60)
}
