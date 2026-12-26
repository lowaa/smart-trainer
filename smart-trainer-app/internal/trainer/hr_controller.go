package trainer

// Tuned against logged rides, where heart rate behaved as a first-order lag (60-80s) with about 10s of
// dead time and 0.3 bpm per watt. The output must stay proportional to the error: accumulating it into the
// output each second made power swing between the minimum and FTP, with heart rate ~10 bpm over target.
const (
	hrControlKp        = 8.0  // watts per bpm of error
	hrControlKi        = 0.08 // watts per bpm of error, per second
	hrControlOutputMin = 50
	// Initial guesses of the power that holds the target; the integral corrects them over time
	hrControlStartFTPMult        = 0.5
	hrControlStartReachedFTPMult = 0.75 // Work intervals have higher targets, which need more power
	// my poor legs
	hrControlMaxFTPMult = 1.0
	// Power for an all-out effort up to a target. Above the limit for holding, because it ends at the target.
	hrReachFTPMult = 1.2
)

// hrController is a PI controller that sets power to reach a target heart rate.
// update must be called once per second.
type hrController struct {
	integral    float64 // watts
	initialized bool
}

func (c *hrController) reset() {
	*c = hrController{}
}

// start sets the power that the controller uses when heart rate is on target
func (c *hrController) start(watts float64) {
	c.integral = watts
	c.initialized = true
}

// update returns the power in watts for the next second
func (c *hrController) update(targetHR, currentHR, ftp float64) float64 {
	if !c.initialized {
		c.start(hrControlStartFTPMult * ftp)
	}

	maxOutput := hrControlMaxFTPMult * ftp
	err := targetHR - currentHR
	output := hrControlKp*err + c.integral

	// Do not integrate further into a limit, or the excess has to unwind after heart rate passes the target
	windingUp := (output >= maxOutput && err > 0) || (output <= hrControlOutputMin && err < 0)
	if !windingUp {
		c.integral += hrControlKi * err
		output = hrControlKp*err + c.integral
	}

	return max(hrControlOutputMin, min(maxOutput, output))
}
