package trainer

import (
	"log"
	"sync"
	"time"

	"github.com/lowaak/smart-trainer/smart-trainer-app/internal/go_func_utils"
)

// workoutCommand represents commands sent to the workout goroutine
type workoutCommand int

const (
	cmdStart workoutCommand = iota
	cmdPause
	cmdStop
	cmdSkipBlock
)

// Sensors report about once per second. This allows for short radio gaps, but a rider must not be
// driven to full power for long by a heart rate that is no longer being measured.
const maxSensorReadingAge = 10 * time.Second

// blockProgress is the position in the workout. Times are workout elapsed times.
type blockProgress struct {
	idx       int           // May be one past the last block, when the workout is complete
	start     time.Duration // When the block started
	waiting   bool          // The block has not reached its target yet
	holdStart time.Duration // When the block's Duration started. Only valid if not waiting
}

func newBlockProgress(workout *Workout, idx int, start time.Duration) blockProgress {
	waiting := workout != nil && idx < len(workout.Blocks) && workout.Blocks[idx].TargetReach != TargetReachNone
	return blockProgress{idx: idx, start: start, waiting: waiting, holdStart: start}
}

// WorkoutManager manages workout execution and communicates with UIModel and DeviceHandler
type WorkoutManager struct {
	model         *UIModel
	deviceHandler *DeviceHandler
	logger        *log.Logger

	// Current workout state (protected by mu)
	mu      sync.RWMutex
	workout *Workout
	status  WorkoutStatus
	ftp     int16 // Functional Threshold Power in watts
	maxHR   int16 // Maximum heart rate in bpm

	// Controller state for HR mode (protected by mu)
	hrControl    hrController
	hrPower      int16 // Power chosen for the current HR mode block
	hrLost       bool
	progress     blockProgress
	lastBlockIdx int // Track block changes to reset the controller

	// Workout data tracking
	tracker  *WorkoutTracker
	recorder *RideRecorder // Only used by the workout goroutine

	// Goroutine management
	cmdChan      chan workoutCommand
	doneChan     chan struct{} // Closed to signal shutdown
	wg           sync.WaitGroup
	shutdownOnce sync.Once
}

// Default values
const (
	DefaultFTP   = 220
	DefaultMaxHR = 185
)

// NewWorkoutManager creates a new WorkoutManager
func NewWorkoutManager(model *UIModel, deviceHandler *DeviceHandler, recorder *RideRecorder, logger *log.Logger) *WorkoutManager {
	if model == nil {
		panic("WorkoutManager: model cannot be nil")
	}
	if deviceHandler == nil {
		panic("WorkoutManager: deviceHandler cannot be nil")
	}
	if recorder == nil {
		panic("WorkoutManager: recorder cannot be nil")
	}
	if logger == nil {
		panic("WorkoutManager: logger cannot be nil")
	}

	wm := &WorkoutManager{
		model:         model,
		deviceHandler: deviceHandler,
		logger:        logger,
		status:        WorkoutStatusIdle,
		ftp:           DefaultFTP,
		maxHR:         DefaultMaxHR,
		lastBlockIdx:  -1,
		tracker:       NewWorkoutTracker(),
		recorder:      recorder,
		cmdChan:       make(chan workoutCommand, 1),
		doneChan:      make(chan struct{}),
	}

	// Start the workout execution goroutine
	wm.wg.Add(1)
	go_func_utils.SafeGo(logger, func() { wm.runWorkoutLoop() })

	return wm
}

// SetFTP sets the Functional Threshold Power value
func (wm *WorkoutManager) SetFTP(ftp int16) {
	wm.mu.Lock()
	wm.ftp = ftp
	wm.mu.Unlock()
	wm.logger.Printf("WorkoutManager: FTP set to %d W", ftp)
}

// GetFTP returns the current FTP value
func (wm *WorkoutManager) GetFTP() int16 {
	wm.mu.RLock()
	defer wm.mu.RUnlock()
	return wm.ftp
}

// SetMaxHR sets the maximum heart rate value
func (wm *WorkoutManager) SetMaxHR(maxHR int16) {
	wm.mu.Lock()
	wm.maxHR = maxHR
	wm.mu.Unlock()
	wm.logger.Printf("WorkoutManager: Max HR set to %d bpm", maxHR)
}

// GetMaxHR returns the current max HR value
func (wm *WorkoutManager) GetMaxHR() int16 {
	wm.mu.RLock()
	defer wm.mu.RUnlock()
	return wm.maxHR
}

// SetWorkout loads a workout for execution
func (wm *WorkoutManager) SetWorkout(workout *Workout) {
	wm.mu.Lock()

	// Can only set workout when idle or ready
	if wm.status == WorkoutStatusRunning || wm.status == WorkoutStatusPaused {
		wm.mu.Unlock()
		wm.logger.Printf("WorkoutManager: Cannot set workout while running or paused")
		return
	}

	wm.workout = workout
	wm.progress = newBlockProgress(workout, 0, 0)
	wm.resetHRControl()
	wm.lastBlockIdx = -1

	wm.tracker = NewWorkoutTracker()

	if workout != nil {
		wm.status = WorkoutStatusReady
		wm.logger.Printf("WorkoutManager: Workout '%s' loaded (duration: %v)", workout.Name, workout.TotalDuration())
	} else {
		wm.status = WorkoutStatusIdle
		wm.logger.Printf("WorkoutManager: Workout cleared")
	}

	state := wm.buildState()
	wm.mu.Unlock()

	// External call after releasing lock
	wm.model.SetWorkoutState(state)
}

// Start begins or resumes workout execution
func (wm *WorkoutManager) Start() {
	wm.mu.RLock()
	status := wm.status
	workout := wm.workout
	wm.mu.RUnlock()

	if workout == nil {
		wm.logger.Printf("WorkoutManager: No workout loaded")
		return
	}

	if status == WorkoutStatusRunning {
		wm.logger.Printf("WorkoutManager: Workout already running")
		return
	}

	if status != WorkoutStatusReady && status != WorkoutStatusPaused {
		wm.logger.Printf("WorkoutManager: Cannot start workout in current state")
		return
	}

	wm.logger.Printf("WorkoutManager: Starting workout")
	wm.cmdChan <- cmdStart
}

// Pause pauses the workout execution
func (wm *WorkoutManager) Pause() {
	wm.mu.RLock()
	status := wm.status
	wm.mu.RUnlock()

	if status != WorkoutStatusRunning {
		wm.logger.Printf("WorkoutManager: Cannot pause - workout not running")
		return
	}

	wm.logger.Printf("WorkoutManager: Pausing workout")
	wm.cmdChan <- cmdPause
}

// SkipBlock ends the current block. A block that waits for a heart rate may never end by itself.
func (wm *WorkoutManager) SkipBlock() {
	wm.mu.RLock()
	status := wm.status
	wm.mu.RUnlock()

	if status != WorkoutStatusRunning {
		wm.logger.Printf("WorkoutManager: Cannot skip block - workout not running")
		return
	}

	wm.cmdChan <- cmdSkipBlock
}

// Stop stops the workout and resets state
func (wm *WorkoutManager) Stop() {
	wm.mu.RLock()
	status := wm.status
	wm.mu.RUnlock()

	if status == WorkoutStatusIdle {
		wm.logger.Printf("WorkoutManager: No workout to stop")
		return
	}

	wm.logger.Printf("WorkoutManager: Stopping workout")
	wm.cmdChan <- cmdStop
}

// Shutdown stops the workout manager and cleans up resources
// Safe to call multiple times - only the first call has effect
func (wm *WorkoutManager) Shutdown() {
	wm.shutdownOnce.Do(func() {
		wm.logger.Printf("WorkoutManager: Shutting down")
		close(wm.doneChan) // Signal goroutine to exit
		wm.wg.Wait()
		wm.logger.Printf("WorkoutManager: Shutdown complete")
	})
}

// --- Private Methods (no locks - caller must handle locking or only external calls) ---

// buildState computes the current workout state based on internal fields.
// MUST be called with mu held (at least read lock).
func (wm *WorkoutManager) buildState() WorkoutState {
	state := WorkoutState{
		Status:  wm.status,
		Workout: wm.workout,
	}

	if wm.workout == nil {
		return state
	}

	if wm.status == WorkoutStatusIdle {
		return state
	}

	elapsed := wm.tracker.GetElapsedTime(nil)
	state.ElapsedTime = elapsed
	state.AvgPowerWatts = wm.tracker.GetWorkoutAvgPower(nil)
	state.AvgHeartRate = wm.tracker.GetWorkoutAvgHeartRate(nil)

	if len(wm.workout.Blocks) == 0 {
		return state
	}

	progress := wm.progress
	if progress.idx >= len(wm.workout.Blocks) {
		return state
	}
	block := &wm.workout.Blocks[progress.idx]

	state.CurrentBlockIdx = progress.idx
	state.WaitingForTarget = progress.waiting
	if progress.waiting {
		state.BlockElapsedTime = elapsed - progress.start
		state.BlockRemainingTime = block.Duration
	} else {
		state.BlockElapsedTime = min(elapsed-progress.holdStart, block.Duration)
		state.BlockRemainingTime = block.Duration - state.BlockElapsedTime
	}
	state.RemainingTime = state.BlockRemainingTime
	for _, later := range wm.workout.Blocks[progress.idx+1:] {
		state.RemainingTime += later.Duration
	}

	if block.TargetMode == BlockTargetModeHeartRate {
		state.TargetHeartRate = int16(wm.targetHR(block))
		state.TargetPowerWatts = wm.hrPower
		state.HeartRateLost = wm.hrLost
		return state
	}

	// FTP mode: interpolate the FTP multiplier for ramps
	state.CurrentTargetFTP = block.StartFTPMult
	if block.Duration > 0 {
		ramp := float64(state.BlockElapsedTime) / float64(block.Duration)
		state.CurrentTargetFTP += (block.EndFTPMult - block.StartFTPMult) * ramp
	}
	state.TargetPowerWatts = int16(state.CurrentTargetFTP * float64(wm.ftp))
	return state
}

func (wm *WorkoutManager) targetHR(block *WorkoutBlock) float64 {
	return block.TargetMaxHRMult * float64(wm.maxHR)
}

// advance moves progress to the block for the elapsed time, and returns false if the workout is complete.
// currentHR is nil if there is no recent reading; a block that is waiting for its target then keeps waiting.
// MUST be called with mu held.
func (wm *WorkoutManager) advance(elapsed time.Duration, currentHR *float64) bool {
	for wm.progress.idx < len(wm.workout.Blocks) {
		block := &wm.workout.Blocks[wm.progress.idx]
		if wm.progress.waiting {
			if currentHR == nil || !block.TargetReach.IsReached(wm.targetHR(block), *currentHR) {
				return true
			}
			wm.logger.Printf("WorkoutManager: Reached target heart rate, holding for %v", block.Duration)
			wm.progress.waiting = false
			wm.progress.holdStart = elapsed
		}

		end := wm.progress.holdStart + block.Duration
		if elapsed < end {
			return true
		}
		wm.progress = newBlockProgress(wm.workout, wm.progress.idx+1, end)
	}
	return false
}

// resetHRControl clears the HR mode state.
// MUST be called with mu held.
func (wm *WorkoutManager) resetHRControl() {
	wm.hrControl.reset()
	wm.hrPower = 0
	wm.hrLost = false
}

// updateHRPower sets the power for an HR mode block. currentHR is nil if there is no recent reading.
// MUST be called with mu held.
func (wm *WorkoutManager) updateHRPower(block *WorkoutBlock, currentHR *float64) {
	if currentHR == nil {
		if !wm.hrLost {
			wm.logger.Printf("WorkoutManager: No heart rate signal - holding %d W", hrControlOutputMin)
		}
		wm.hrLost = true
		wm.hrPower = hrControlOutputMin
		return
	}
	if wm.hrLost {
		wm.logger.Printf("WorkoutManager: Heart rate signal is back")
	}
	wm.hrLost = false

	targetHR := wm.targetHR(block)
	ftp := float64(wm.ftp)
	if block.TargetReach == TargetReachFalling {
		// Recovery: the controller would add power when heart rate falls below the target
		wm.hrPower = hrControlOutputMin
		return
	}
	if wm.progress.waiting {
		// The controller eases off near the target, which would make the wait much longer
		wm.hrPower = int16(hrReachFTPMult * ftp)
		return
	}

	if block.TargetReach == TargetReachRising && !wm.hrControl.initialized {
		wm.hrControl.start(hrControlStartReachedFTPMult * ftp)
	}
	wm.hrPower = int16(wm.hrControl.update(targetHR, *currentHR, ftp))
	wm.logger.Printf("WorkoutManager: HR control - target=%.0f, current=%.0f, output=%dW", targetHR, *currentHR, wm.hrPower)
}

// sendTargetPower sends the target power to the trainer via DeviceHandler, and returns true if it was sent.
// No lock needed - only makes external calls.
func (wm *WorkoutManager) sendTargetPower(watts int16) bool {
	// Get trainer address from control state
	trainerState := wm.model.GetTrainerControlState()
	if !trainerState.ControlAcquired {
		wm.logger.Printf("WorkoutManager: Cannot set power - trainer control not acquired")
		return false
	}

	if trainerState.ConnectedAddress == "" {
		wm.logger.Printf("WorkoutManager: Cannot set power - no trainer connected")
		return false
	}

	err := wm.deviceHandler.SetTargetPower(trainerState.ConnectedAddress, watts)
	if err != nil {
		wm.logger.Printf("WorkoutManager: Failed to set target power: %v", err)
		return false
	}

	// Update model with new target power
	wm.model.SetTargetPower(watts)
	wm.logger.Printf("WorkoutManager: Set target power to %d W", watts)
	return true
}

// tickResult holds the result of processing a timer tick
type tickResult struct {
	state     WorkoutState
	skip      bool // status wasn't running, skip this tick
	completed bool // workout just completed
}

// handleTick processes a timer tick under lock and returns what actions to take.
// currentHR is nil if there is no recent reading.
func (wm *WorkoutManager) handleTick(currentHR *float64) tickResult {
	wm.mu.Lock()
	defer wm.mu.Unlock()

	if wm.status != WorkoutStatusRunning {
		return tickResult{skip: true}
	}

	if !wm.advance(wm.tracker.GetElapsedTime(nil), currentHR) {
		wm.status = WorkoutStatusIdle
		return tickResult{state: wm.buildState(), completed: true}
	}

	state := wm.buildState()
	block := &wm.workout.Blocks[state.CurrentBlockIdx]

	// Check if block changed
	blockChanged := state.CurrentBlockIdx != wm.lastBlockIdx
	if blockChanged {
		wm.logger.Printf("WorkoutManager: Moved to block %d", state.CurrentBlockIdx)
		wm.resetHRControl()
		wm.lastBlockIdx = state.CurrentBlockIdx
	}

	if block.TargetMode == BlockTargetModeHeartRate {
		wm.updateHRPower(block, currentHR)
		state.TargetPowerWatts = wm.hrPower
		state.HeartRateLost = wm.hrLost
	}

	return tickResult{state: state}
}

// readHeartRate returns the current heart rate, or nil if there is no usable reading
func (wm *WorkoutManager) readHeartRate(now time.Time) *float64 {
	hr := wm.model.GetFreshMetric(MetricHeartRate, now, maxSensorReadingAge)
	// Monitors report 0 when they lose skin contact
	if hr == nil || *hr <= 0 {
		return nil
	}
	return hr
}

// runWorkoutLoop is the main goroutine that manages workout execution.
func (wm *WorkoutManager) runWorkoutLoop() {
	defer wm.wg.Done()
	defer wm.recorder.Close()

	ticker := time.NewTicker(1 * time.Second)
	ticker.Stop() // Start stopped, will be started when workout starts

	var lastTargetPower int16 = -1

	for {
		select {
		case <-wm.doneChan:
			ticker.Stop()
			wm.logger.Printf("WorkoutManager: Goroutine exiting")
			return

		case cmd := <-wm.cmdChan:
			switch cmd {
			case cmdStart:
				var freshStart bool
				state := func() WorkoutState {
					wm.mu.Lock()
					defer wm.mu.Unlock()
					freshStart = wm.status == WorkoutStatusReady
					wm.status = WorkoutStatusRunning
					wm.resetHRControl()
					wm.lastBlockIdx = -1
					return wm.buildState()
				}()

				if freshStart {
					wm.tracker.Start(nil)
					wm.recorder.Start(state.Workout.Name, time.Now())
				} else {
					wm.tracker.Resume(nil)
				}
				ticker.Reset(1 * time.Second)
				wm.model.SetWorkoutState(state)
				wm.logger.Printf("WorkoutManager: Workout started")

			case cmdPause:
				ticker.Stop()
				wm.tracker.Pause(nil)
				state := func() WorkoutState {
					wm.mu.Lock()
					defer wm.mu.Unlock()
					wm.status = WorkoutStatusPaused
					return wm.buildState()
				}()

				wm.model.SetWorkoutState(state)
				wm.logger.Printf("WorkoutManager: Workout paused")

			case cmdSkipBlock:
				wm.mu.Lock()
				// The workout may have completed or paused since the command was sent
				if wm.status == WorkoutStatusRunning {
					wm.logger.Printf("WorkoutManager: Skipping block %d", wm.progress.idx)
					wm.progress = newBlockProgress(wm.workout, wm.progress.idx+1, wm.tracker.GetElapsedTime(nil))
				}
				wm.mu.Unlock()

			case cmdStop:
				ticker.Stop()
				wm.tracker.Stop(nil)
				wm.recorder.Close()
				state := func() WorkoutState {
					wm.mu.Lock()
					defer wm.mu.Unlock()
					wm.tracker = NewWorkoutTracker()
					wm.status = WorkoutStatusReady
					wm.progress = newBlockProgress(wm.workout, 0, 0)
					wm.resetHRControl()
					wm.lastBlockIdx = -1
					return wm.buildState()
				}()

				lastTargetPower = -1
				wm.model.SetWorkoutState(state)
				wm.logger.Printf("WorkoutManager: Workout stopped and reset")
			}

		case <-ticker.C:
			now := time.Now()

			currentHR := wm.readHeartRate(now)

			result := wm.handleTick(currentHR)

			if result.skip {
				continue
			}

			if result.completed {
				ticker.Stop()
				wm.tracker.Stop(nil)
				wm.recorder.Close()
				wm.model.SetWorkoutState(result.state)
				wm.logger.Printf("WorkoutManager: Workout complete!")
				continue
			}

			// Only remember power that was sent, so a failed write is retried on the next tick
			targetPower := result.state.TargetPowerWatts
			if targetPower != lastTargetPower && wm.sendTargetPower(targetPower) {
				lastTargetPower = targetPower
			}

			data := WorkoutData{Power: float64(targetPower)}
			if currentHR != nil {
				data.HeartRate = *currentHR
			}
			wm.tracker.Submit(&now, data)
			wm.recorder.Record(&RideSample{
				Timestamp:   now,
				State:       &result.state,
				HeartRate:   currentHR,
				ActualPower: wm.model.GetFreshMetric(MetricInstantaneousPower, now, maxSensorReadingAge),
				Cadence:     wm.model.GetFreshMetric(MetricInstantaneousCadence, now, maxSensorReadingAge),
			})

			wm.model.SetWorkoutState(result.state)
		}
	}
}
