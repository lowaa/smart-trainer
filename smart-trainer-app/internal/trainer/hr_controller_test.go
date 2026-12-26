package trainer

import (
	"fmt"
	"math"
	"testing"

	"github.com/stretchr/testify/assert"
)

// simulatedRider is a first-order lag with dead time. The values used below were fitted to logged rides.
type simulatedRider struct {
	hr, restHR, bpmPerWatt, lagSeconds float64
	pendingPower                       []float64 // one entry per second of dead time
}

func (r *simulatedRider) step(power float64) {
	r.pendingPower = append(r.pendingPower, power)
	effective := r.pendingPower[0]
	r.pendingPower = r.pendingPower[1:]
	r.hr += (r.restHR + r.bpmPerWatt*effective - r.hr) / r.lagSeconds
}

func TestHRController_ReachesAndHoldsTarget(t *testing.T) {
	const ftp = 220.0
	riders := []simulatedRider{
		{restHR: 115, bpmPerWatt: 0.30, lagSeconds: 80},
		{restHR: 105, bpmPerWatt: 0.30, lagSeconds: 60},
	}
	for _, rider := range riders {
		for _, target := range []float64{148, 157} {
			t.Run(fmt.Sprintf("rest %.0f target %.0f", rider.restHR, target), func(t *testing.T) {
				rider := rider
				rider.hr = 120
				rider.pendingPower = make([]float64, 10)
				controller := &hrController{}

				peak, settledError := 0.0, 0.0
				minPower, maxPower := math.Inf(1), math.Inf(-1)
				for second := range 25 * 60 {
					power := controller.update(target, math.Floor(rider.hr), ftp) // monitors report whole bpm
					rider.step(power)
					peak = math.Max(peak, rider.hr)
					if second >= 15*60 {
						settledError = math.Max(settledError, math.Abs(rider.hr-target))
						minPower, maxPower = math.Min(minPower, power), math.Max(maxPower, power)
					}
				}

				assert.Less(t, peak-target, 4.0, "overshoot in bpm")
				assert.Less(t, settledError, 2.0, "settled error in bpm")
				assert.Less(t, maxPower-minPower, 20.0, "settled power swing in watts")
			})
		}
	}
}

func TestHRController_DoesNotWindUpAtPowerCap(t *testing.T) {
	controller := &hrController{}
	for range 600 {
		assert.Equal(t, 220.0, controller.update(157, 100, 220))
	}
	assert.Less(t, controller.update(157, 157, 220), 130.0, "power should come down as soon as the target is reached")
}
