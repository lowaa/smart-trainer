package trainer

import (
	"io"
	"log"
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newTestHRIntervals() *HRIntervals {
	return &HRIntervals{
		WorkMaxHRMult:     0.85,
		WorkHold:          1 * time.Minute,
		RecoveryMaxHRMult: 0.50,
		RecoveryHold:      2 * time.Minute,
		Repeats:           2,
		TargetCadence:     90,
	}
}

func TestHRIntervals_Blocks(t *testing.T) {
	blocks := newTestHRIntervals().Blocks()

	var got []string
	for i := range blocks {
		got = append(got, blocks[i].TargetDescription()+" "+blocks[i].Duration.String())
		assert.Equal(t, 90, blocks[i].TargetCadence)
	}
	assert.Equal(t, []string{
		"50% → 65% FTP 2m0s",
		"Reach 85% Max HR, hold 1m0s",
		"Reach 50% Max HR, hold 2m0s",
		"Reach 85% Max HR, hold 1m0s",
		"Reach 50% Max HR, hold 2m0s",
		"50% → 40% FTP 2m0s",
	}, got)
}

func TestWorkoutBlock_TargetDescription_ConstantFTP(t *testing.T) {
	block := &WorkoutBlock{StartFTPMult: 0.65, EndFTPMult: 0.65}
	assert.Equal(t, "65% FTP", block.TargetDescription())
}

func newTestHRWorkoutManager(blocks []WorkoutBlock) *WorkoutManager {
	workout := &Workout{Name: "test", Blocks: blocks}
	return &WorkoutManager{
		logger:       log.New(io.Discard, "", 0),
		workout:      workout,
		progress:     newBlockProgress(workout, 0, 0),
		status:       WorkoutStatusRunning,
		ftp:          200,
		maxHR:        200,
		lastBlockIdx: -1,
	}
}

// tickAt backdates the start, to move the workout to a given point without waiting
func tickAt(wm *WorkoutManager, elapsed time.Duration, currentHR *float64) WorkoutState {
	start := time.Now().Add(-elapsed)
	wm.tracker = NewWorkoutTracker()
	wm.tracker.Start(&start)
	return wm.handleTick(currentHR).state
}

func bpm(value float64) *float64 { return &value }

func timedHRBlock() []WorkoutBlock {
	return []WorkoutBlock{{TargetMode: BlockTargetModeHeartRate, TargetMaxHRMult: 0.85, Duration: time.Hour}}
}

func TestWorkoutManager_HRIntervalsWaitForTargetThenHold(t *testing.T) {
	// Max HR is 200, so work targets 170 bpm and recovery targets 100 bpm. The warmup ends at 2:00.
	wm := newTestHRWorkoutManager(newTestHRIntervals().Blocks())
	steps := []struct {
		name    string
		at      time.Duration
		hr      *float64
		block   int
		waiting bool
		power   int16 // 0 = not checked, because the controller decides
	}{
		{"warmup", 1 * time.Minute, bpm(110), 0, false, 0},
		{"work starts all out", 2*time.Minute + time.Second, bpm(120), 1, true, 240},
		{"no time limit, and no easing off near the target", 20 * time.Minute, bpm(169), 1, true, 240},
		{"signal loss is not the target", 21 * time.Minute, nil, 1, true, hrControlOutputMin},
		{"target reached", 22 * time.Minute, bpm(170), 1, false, 0},
		{"a dip does not restart the hold", 22*time.Minute + 59*time.Second, bpm(165), 1, false, 0},
		{"recovery starts one minute after reaching", 23*time.Minute + time.Second, bpm(171), 2, true, hrControlOutputMin},
		{"recovery has no time limit", 40 * time.Minute, bpm(101), 2, true, hrControlOutputMin},
		{"recovered", 41 * time.Minute, bpm(100), 2, false, hrControlOutputMin},
		{"recovery adds no power below the target", 42*time.Minute + 59*time.Second, bpm(80), 2, false, hrControlOutputMin},
		{"second work interval", 43*time.Minute + time.Second, bpm(100), 3, true, 240},
	}
	for _, step := range steps {
		state := tickAt(wm, step.at, step.hr)
		require.Equal(t, step.block, state.CurrentBlockIdx, step.name)
		assert.Equal(t, step.waiting, state.WaitingForTarget, step.name)
		if step.power != 0 {
			assert.Equal(t, step.power, state.TargetPowerWatts, step.name)
		}
	}
}

func TestWorkoutManager_OpenEndedTimes(t *testing.T) {
	wm := newTestHRWorkoutManager(newTestHRIntervals().Blocks())

	waiting := tickAt(wm, 10*time.Minute, bpm(120))
	assert.InDelta(t, 8*60, waiting.BlockElapsedTime.Seconds(), 1, "time spent reaching the target")
	assert.InDelta(t, (1+2+1+2+2)*60, waiting.RemainingTime.Seconds(), 1, "waiting must not use up the remaining time")

	tickAt(wm, 11*time.Minute, bpm(170))
	holding := tickAt(wm, 11*time.Minute+20*time.Second, bpm(170))
	assert.InDelta(t, 20, holding.BlockElapsedTime.Seconds(), 1)
	assert.InDelta(t, 40, holding.BlockRemainingTime.Seconds(), 1)
}

func TestWorkoutManager_CompletesAfterOpenEndedBlocks(t *testing.T) {
	wm := newTestHRWorkoutManager([]WorkoutBlock{
		{TargetMode: BlockTargetModeHeartRate, TargetMaxHRMult: 0.85, TargetReach: TargetReachRising, Duration: time.Minute},
	})
	tickAt(wm, time.Hour, bpm(120))
	tickAt(wm, time.Hour+time.Second, bpm(170))
	assert.Equal(t, WorkoutStatusRunning, wm.status)
	tickAt(wm, time.Hour+62*time.Second, bpm(170))
	assert.Equal(t, WorkoutStatusIdle, wm.status)
}

// Runs full intervals with the simulated rider, to check that work holds stay near the target
func TestWorkoutManager_HRIntervalsHoldTargetForSimulatedRider(t *testing.T) {
	wm := newTestHRWorkoutManager((&HRIntervals{
		WorkMaxHRMult: 0.90, WorkHold: time.Minute, RecoveryMaxHRMult: 0.70, RecoveryHold: time.Minute, Repeats: 3,
	}).Blocks())
	wm.ftp, wm.maxHR = 220, 185
	rider := &simulatedRider{hr: 90, restHR: 105, bpmPerWatt: 0.30, lagSeconds: 60, pendingPower: make([]float64, 10)}

	holdSeconds := 0
	for second := 1; wm.status == WorkoutStatusRunning; second++ {
		require.Less(t, second, 3600, "the workout should finish")
		state := tickAt(wm, time.Duration(second)*time.Second, bpm(math.Floor(rider.hr)))
		if !state.WaitingForTarget && state.TargetHeartRate == 166 {
			assert.LessOrEqual(t, state.TargetPowerWatts, int16(220), "only the effort may go above FTP")
			holdSeconds++
			assert.InDelta(t, 166.5, rider.hr, 5, "second %d", second)
		}
		rider.step(float64(state.TargetPowerWatts))
	}
	assert.InDelta(t, 3*60, holdSeconds, 3)
}

func TestWorkoutManager_LostHeartRateHoldsMinimumPower(t *testing.T) {
	wm := newTestHRWorkoutManager(timedHRBlock())

	before := tickAt(wm, time.Minute, bpm(165))
	assert.False(t, before.HeartRateLost)
	assert.Greater(t, before.TargetPowerWatts, int16(hrControlOutputMin))

	for range 60 {
		lost := tickAt(wm, time.Minute, nil)
		assert.True(t, lost.HeartRateLost)
		assert.EqualValues(t, hrControlOutputMin, lost.TargetPowerWatts)
	}

	after := tickAt(wm, time.Minute, bpm(165))
	assert.False(t, after.HeartRateLost)
	assert.InDelta(t, before.TargetPowerWatts, after.TargetPowerWatts, 2, "the gap should not disturb the controller")
}

func TestWorkoutManager_LostHeartRateDoesNotAffectFTPBlocks(t *testing.T) {
	warmup := tickAt(newTestHRWorkoutManager(newTestHRIntervals().Blocks()), time.Second, nil)
	assert.False(t, warmup.HeartRateLost)
	assert.InDelta(t, 100, warmup.TargetPowerWatts, 1)
}

func TestFormatDuration(t *testing.T) {
	assert.Equal(t, "15 sec", formatDuration(15*time.Second))
	assert.Equal(t, "1 min", formatDuration(time.Minute))
	assert.Equal(t, "1h 5m", formatDuration(65*time.Minute))
}
