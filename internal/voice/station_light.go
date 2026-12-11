package voice

import (
	"bytes"
	"context"
	"log"
	"os"
	"os/exec"
	"syscall"
	"time"
)

const yellowPattern = "loop\nf2bb00 f2bb00 f2bb00 f2bb00 f2bb00 f2bb00 500\n"

func stationMicUnmuted() bool {
	value, err := os.ReadFile("/sys/class/gpio/gpio414/value")
	return err == nil && bytes.Equal(bytes.TrimSpace(value), []byte("1"))
}

func stationLightCommand(ctx context.Context, pattern string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "/system/vendor/quasar/led_util", pattern)
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 500 * time.Millisecond
	return cmd
}

func clearSessionLight(report *log.Logger) {
	if !stationMicUnmuted() {
		return
	}
	// The driver keeps the last frame after led_util exits. Apply the firmware's
	// all-black idle pattern with a fresh context after the yellow player stops.
	ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancel()
	cmd := stationLightCommand(ctx, "/system/vendor/quasar/ledpatterns/unmute.led")
	if err := cmd.Run(); err != nil && ctx.Err() == nil {
		report.Print("Could not clear the ChatGPT session light.")
	}
}

func showSessionLight(parent context.Context, report *log.Logger) {
	if !stationMicUnmuted() {
		return
	}
	file, err := os.CreateTemp("", "chatgpt-yellow-*.led")
	if err != nil {
		return
	}
	defer os.Remove(file.Name())
	_, writeErr := file.WriteString(yellowPattern)
	closeErr := file.Close()
	if writeErr != nil || closeErr != nil {
		return
	}
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	cmd := stationLightCommand(ctx, file.Name())
	if cmd.Start() != nil {
		report.Print("Could not start the ChatGPT session light.")
		return
	}
	defer clearSessionLight(report)
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	ticker := time.NewTicker(120 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			<-done
			return
		case err := <-done:
			if err != nil && ctx.Err() == nil {
				report.Print("The ChatGPT session light stopped early.")
			}
			return
		case <-ticker.C:
			if !stationMicUnmuted() {
				cancel()
				<-done
				return
			}
		}
	}
}
