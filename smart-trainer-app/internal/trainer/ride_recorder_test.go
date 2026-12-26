package trainer

import (
	"encoding/csv"
	"io"
	"log"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func readRideFiles(t *testing.T, dir string) [][][]string {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(dir, "*.csv"))
	require.NoError(t, err)
	var rides [][][]string
	for _, path := range paths {
		file, err := os.Open(path)
		require.NoError(t, err)
		rows, err := csv.NewReader(file).ReadAll()
		require.NoError(t, file.Close())
		require.NoError(t, err)
		rides = append(rides, rows)
	}
	return rides
}

func TestRideRecorder_WritesOneFilePerRide(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "rides")
	recorder := NewRideRecorder(dir, log.New(io.Discard, "", 0))
	defer recorder.Close()
	now := time.Date(2026, 12, 26, 8, 0, 0, 0, time.UTC)
	state := &WorkoutState{
		Workout:          &Workout{Name: "HR 85%/50%", Blocks: newTestHRIntervals().Blocks()},
		CurrentBlockIdx:  1,
		ElapsedTime:      130 * time.Second,
		TargetHeartRate:  157,
		TargetPowerWatts: 180,
		WaitingForTarget: true,
	}

	recorder.Start(state.Workout.Name, now)
	recorder.Record(&RideSample{Timestamp: now, State: state, HeartRate: bpm(150), ActualPower: bpm(178), Cadence: bpm(91)})
	recorder.Record(&RideSample{Timestamp: now, State: state})
	recorder.Start(state.Workout.Name, now.Add(time.Hour))
	recorder.Close()
	recorder.Record(&RideSample{Timestamp: now, State: state})

	assert.FileExists(t, filepath.Join(dir, "2026-12-26_080000.000_hr-85-50.csv"))
	assert.Equal(t, [][][]string{
		{
			rideCSVHeader,
			{"2026-12-26T08:00:00Z", "130", "2", "Reach 85% Max HR, hold", "157", "150", "180", "178", "91", "reach"},
			{"2026-12-26T08:00:00Z", "130", "2", "Reach 85% Max HR, hold", "157", "", "180", "", "", "reach"},
		},
		{rideCSVHeader},
	}, readRideFiles(t, dir))
}

func TestRideRecorder_UnwritableDirectoryDoesNotPanic(t *testing.T) {
	blocker := filepath.Join(t.TempDir(), "file")
	require.NoError(t, os.WriteFile(blocker, nil, 0600))
	recorder := NewRideRecorder(filepath.Join(blocker, "rides"), log.New(io.Discard, "", 0))

	recorder.Start("ride", time.Now())
	recorder.Record(&RideSample{State: &WorkoutState{}})
	recorder.Close()
}

func TestWorkoutManager_RecordsRide(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	logger := log.New(io.Discard, "", 0)
	bt := NewMockBTManager(logger)
	model := NewUIModel(bt, logger, make(chan string))
	defer model.Shutdown()
	deviceHandler := NewDeviceHandler(model, bt, logger)
	defer deviceHandler.Shutdown()
	dir := t.TempDir()
	wm := NewWorkoutManager(model, deviceHandler, NewRideRecorder(dir, logger), logger)
	defer wm.Shutdown()

	states := make(chan WorkoutState, 10)
	defer model.ListenToWorkoutState(states)()

	model.SetMetrics(MetricData{MetricHeartRate: 120, MetricInstantaneousPower: 95})
	wm.SetWorkout(&Workout{Name: "ride", Blocks: []WorkoutBlock{
		{TargetMode: BlockTargetModeHeartRate, TargetMaxHRMult: 0.85, Duration: time.Hour},
	}})
	wm.Start()
	require.Eventually(t, func() bool { return (<-states).TargetPowerWatts > 0 }, 10*time.Second, time.Millisecond)
	wm.Shutdown()

	rides := readRideFiles(t, dir)
	require.Len(t, rides, 1)
	require.GreaterOrEqual(t, len(rides[0]), 2)
	assert.Equal(t, []string{"1", "85% Max HR", "157", "120", "220", "95", "", ""}, rides[0][1][2:])
}

func TestWorkoutManager_SkipBlock(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	logger := log.New(io.Discard, "", 0)
	bt := NewMockBTManager(logger)
	model := NewUIModel(bt, logger, make(chan string))
	defer model.Shutdown()
	deviceHandler := NewDeviceHandler(model, bt, logger)
	defer deviceHandler.Shutdown()
	wm := NewWorkoutManager(model, deviceHandler, NewRideRecorder(t.TempDir(), logger), logger)
	defer wm.Shutdown()
	states := make(chan WorkoutState, 10)
	defer model.ListenToWorkoutState(states)()

	// No heart rate, so the first block would wait forever
	blocks := newTestHRIntervals().Blocks()[1:3]
	wm.SetWorkout(&Workout{Name: "skip", Blocks: blocks})
	wm.Start()
	require.Eventually(t, func() bool { return (<-states).Status == WorkoutStatusRunning }, 10*time.Second, time.Millisecond)
	wm.SkipBlock()
	require.Eventually(t, func() bool { return (<-states).CurrentBlockIdx == 1 }, 10*time.Second, time.Millisecond)
	wm.SkipBlock()
	require.Eventually(t, func() bool { return (<-states).Status == WorkoutStatusIdle }, 10*time.Second, time.Millisecond)
}

func TestUIModel_GetFreshMetric(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	logger := log.New(io.Discard, "", 0)
	model := NewUIModel(NewMockBTManager(logger), logger, make(chan string))
	defer model.Shutdown()

	assert.Nil(t, model.GetFreshMetric(MetricHeartRate, time.Now(), time.Minute), "never received")

	model.SetMetric(MetricHeartRate, 104)
	value := model.GetFreshMetric(MetricHeartRate, time.Now(), time.Minute)
	require.NotNil(t, value)
	assert.Equal(t, 104.0, *value)

	later := time.Now().Add(2 * time.Minute)
	model.SetMetric(MetricInstantaneousPower, 100)
	assert.Nil(t, model.GetFreshMetric(MetricHeartRate, later, time.Minute), "the last value must expire")
}
