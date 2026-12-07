package watchrun

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"ttc/internal/prompts"
)

const (
	stopRequestSignal = syscall.SIGUSR1
	stopGrace         = 5 * time.Second
	stopSettle        = 5 * time.Second
)

// superviseGroup owns group signaling until the leader exits. The caller pins
// the leader's PID until this function returns so the group ID cannot be reused.
func superviseGroup(pgid int, signals <-chan os.Signal, done <-chan error, drainUntil chan<- time.Time, acknowledge func() error) (result error) {
	var deadline time.Time
	var timer *time.Timer
	var alarm <-chan time.Time
	var killedAt time.Time
	var ack chan error
	request := func() error {
		if !deadline.IsZero() {
			return nil // Repeated stop requests do not extend the grace period.
		}
		if err := signalGroup(pgid, syscall.SIGTERM); err != nil {
			return err
		}
		deadline = time.Now().Add(stopGrace)
		drainUntil <- deadline.Add(DrainTimeout)
		timer = time.NewTimer(time.Until(deadline))
		alarm = timer.C
		ack = make(chan error, 1)
		go func() { ack <- acknowledge() }()
		return nil
	}
	defer func() {
		if timer != nil {
			timer.Stop()
		}
		if ack != nil {
			result = errors.Join(result, <-ack)
		}
	}()
	for {
		select {
		case s := <-signals:
			if s == stopRequestSignal {
				if err := request(); err != nil {
					return err
				}
			} else {
				_ = signalGroup(pgid, s.(syscall.Signal))
			}
		case <-alarm:
			if err := signalGroup(pgid, syscall.SIGKILL); err != nil {
				return err
			}
			killedAt, alarm = time.Now(), nil
		case waitErr := <-done:
			if waitErr != nil {
				return nil // The caller records the wait error.
			}
			// The stop request and the leader's exit may become ready together.
			// Check the buffered signals before deciding no stop is in progress.
			for range len(signals) {
				if <-signals == stopRequestSignal {
					if err := request(); err != nil {
						return err
					}
				}
			}
			if deadline.IsZero() {
				return nil
			}
			return settleGroup(pgid, deadline, killedAt)
		}
	}
}

func settleGroup(pgid int, deadline, killedAt time.Time) error {
	// The leader may have exited on TERM while descendants kept running. A
	// /proc scan isn't an atomic membership check (members can fork and exit).
	// Keep the deadline armed and send KILL to the original, still-pinned group.
	if killedAt.IsZero() {
		time.Sleep(time.Until(deadline))
		if err := signalGroup(pgid, syscall.SIGKILL); err != nil {
			return err
		}
		killedAt = time.Now()
	}
	until := killedAt.Add(stopSettle)
	for {
		live, err := groupHasLiveMembers(pgid)
		if err != nil {
			return fmt.Errorf(prompts.WatchStopInspectGroup, err)
		}
		if !live {
			return nil
		}
		left := time.Until(until)
		if left <= 0 {
			return errors.New(prompts.WatchStopGroupStillLive)
		}
		time.Sleep(min(left, 100*time.Millisecond))
	}
}

func groupHasLiveMembers(pgid int) (bool, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return false, err
	}
	group := strconv.Itoa(pgid)
	for _, entry := range entries {
		if !entry.IsDir() || !decimalID(entry.Name()) {
			continue
		}
		fields, err := readProcessStat(filepath.Join("/proc", entry.Name(), "stat"))
		if processGone(err) || errors.Is(err, os.ErrPermission) {
			continue
		}
		if err != nil {
			return false, err
		}
		if fields[2] == group && ((fields[0] != "Z" && fields[0] != "X") || fields[17] != "1") {
			return true, nil
		}
	}
	return false, nil
}

func signalGroup(pgid int, signal syscall.Signal) error {
	if err := syscall.Kill(-pgid, signal); err != nil && !errors.Is(err, syscall.ESRCH) {
		return fmt.Errorf(prompts.WatchStopSignalGroup, signal, err)
	}
	return nil
}
