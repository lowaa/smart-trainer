package trainer

import (
	"encoding/csv"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var rideCSVHeader = []string{
	"timestamp", "elapsed_s", "block", "block_target",
	"target_hr", "heart_rate", "target_power", "actual_power", "cadence", "phase",
}

var nonSlugChars = regexp.MustCompile(`[^a-z0-9]+`)

// RideSample is one row of a ride file. Nil readings had no recent sensor data and are left blank.
type RideSample struct {
	Timestamp   time.Time
	State       *WorkoutState
	HeartRate   *float64
	ActualPower *float64
	Cadence     *float64
}

// RideRecorder writes one CSV file per workout. Failures are logged and never interrupt the workout.
// Not safe for concurrent use.
type RideRecorder struct {
	dir    string
	logger *log.Logger
	file   *os.File
	writer *csv.Writer
}

func NewRideRecorder(dir string, logger *log.Logger) *RideRecorder {
	return &RideRecorder{dir: dir, logger: logger}
}

// DefaultRideDir is outside the logs folder so that log rotation does not delete rides
func DefaultRideDir() string {
	return filepath.Join(appDataDir(), "rides")
}

// Start opens a new ride file, closing any previous one
func (r *RideRecorder) Start(workoutName string, now time.Time) {
	r.Close()

	if err := os.MkdirAll(r.dir, 0700); err != nil {
		r.logger.Printf("RideRecorder: cannot create %s, ride will not be saved: %v", r.dir, err)
		return
	}
	slug := strings.Trim(nonSlugChars.ReplaceAllString(strings.ToLower(workoutName), "-"), "-")
	path := filepath.Join(r.dir, fmt.Sprintf("%s_%s.csv", now.Format("2006-01-02_150405.000"), slug))
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		r.logger.Printf("RideRecorder: cannot create ride file, ride will not be saved: %v", err)
		return
	}

	r.file = file
	r.writer = csv.NewWriter(file)
	r.logger.Printf("RideRecorder: saving ride to %s", path)
	r.writeRow(rideCSVHeader)
}

// Record appends one sample. It does nothing if no ride is open.
func (r *RideRecorder) Record(sample *RideSample) {
	if r.file == nil {
		return
	}

	state := sample.State
	blockTarget, targetHR, phase := "", "", ""
	if state.Workout != nil && state.CurrentBlockIdx < len(state.Workout.Blocks) {
		block := &state.Workout.Blocks[state.CurrentBlockIdx]
		blockTarget = block.TargetDescription()
		if state.WaitingForTarget {
			phase = "reach"
		} else if block.TargetReach != TargetReachNone {
			phase = "hold"
		}
	}
	if state.TargetHeartRate > 0 {
		targetHR = strconv.Itoa(int(state.TargetHeartRate))
	}

	r.writeRow([]string{
		sample.Timestamp.Format(time.RFC3339),
		strconv.Itoa(int(state.ElapsedTime.Seconds())),
		strconv.Itoa(state.CurrentBlockIdx + 1),
		blockTarget,
		targetHR,
		formatReading(sample.HeartRate),
		strconv.Itoa(int(state.TargetPowerWatts)),
		formatReading(sample.ActualPower),
		formatReading(sample.Cadence),
		phase,
	})
}

// Close closes the current ride file. Safe to call when no ride is open.
func (r *RideRecorder) Close() {
	if r.file == nil {
		return
	}
	if err := r.file.Close(); err != nil {
		r.logger.Printf("RideRecorder: failed to close ride file: %v", err)
	}
	r.file = nil
	r.writer = nil
}

// writeRow flushes every row so that a crash loses at most the current second
func (r *RideRecorder) writeRow(row []string) {
	_ = r.writer.Write(row) // the csv writer keeps the error, which Error returns below
	r.writer.Flush()
	if err := r.writer.Error(); err != nil {
		r.logger.Printf("RideRecorder: write failed, rest of the ride will not be saved: %v", err)
		r.Close()
	}
}

func formatReading(value *float64) string {
	if value == nil {
		return ""
	}
	return strconv.FormatFloat(*value, 'f', 0, 64)
}
