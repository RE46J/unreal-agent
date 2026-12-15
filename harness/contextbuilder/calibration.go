package contextbuilder

import "math"

// A provider does not report the input this builder estimates. Claude Code adds
// its own system prompt and tools (about 26k tokens for a main session) and
// every provider tokenizes the rest at its own ratio. Keeping the fixed part and
// the ratio apart matters: one ratio measured at 1.6 near the window end sizes a
// 100k target into about 117k reported tokens, because that ratio is the fixed
// part spread over a smaller window.
//
// A completed request pairs the provider's reported input with this builder's
// estimate for the same request, so a session learns each provider's fixed part
// and ratio. The model sizes window rebuilds only: admission keeps comparing the
// uncorrected estimate and the provider's own input with the configured budget.
type estimateCalibration struct {
	samples                  int
	estimate, actual         float64
	estimateSquared, product float64
}

// These bounds belong to the estimate, so one anomalous request cannot grow a
// rebuilt window far past its target. They are not admission limits.
const (
	minCalibrationRatio = 1.0
	maxCalibrationRatio = 3.0
	// Estimates that barely vary cannot separate a fixed part from a ratio; the
	// slope would fit noise. Comparing it with the mean keeps the check scale free.
	minCalibrationSpread = 0.05
)

func (c *estimateCalibration) observe(estimate, actual int64) {
	if estimate <= 0 || actual <= 0 {
		return
	}
	x, y := float64(estimate), float64(actual)
	c.samples++
	c.estimate += x
	c.actual += y
	c.estimateSquared += x * x
	c.product += x * y
}

// model returns the fixed part and the ratio of reported tokens to estimated
// tokens. Before any measurement it keeps the raw estimate. One sample, or
// estimates that barely vary, fixes only the ratio.
func (c *estimateCalibration) model() (fixed, ratio float64) {
	if c.samples == 0 || c.estimate <= 0 {
		return 0, 1
	}
	n := float64(c.samples)
	meanEstimate, meanActual := c.estimate/n, c.actual/n
	variance := c.estimateSquared/n - meanEstimate*meanEstimate
	if c.samples < 2 || variance <= (minCalibrationSpread*meanEstimate)*(minCalibrationSpread*meanEstimate) {
		return 0, clampCalibrationRatio(meanActual / meanEstimate)
	}
	ratio = clampCalibrationRatio((c.product/n - meanEstimate*meanActual) / variance)
	return max(0, meanActual-ratio*meanEstimate), ratio
}

func clampCalibrationRatio(ratio float64) float64 {
	switch {
	case !(ratio > minCalibrationRatio): // also rejects NaN
		return minCalibrationRatio
	case ratio > maxCalibrationRatio:
		return maxCalibrationRatio
	}
	return ratio
}

// calibrationKey names the measurement a session learns. One provider can
// serve models whose ratio differs (Sol 1.15, Luna 1.06), so the model is part
// of the key; an empty model measures the provider alone.
func calibrationKey(provider, model string) string {
	if model == "" {
		return provider
	}
	return provider + "/" + model
}

func (b *builder) observeCalibration(provider, model string, estimate, actual int64) {
	if estimate <= 0 || actual <= 0 {
		return
	}
	if b.calibration == nil {
		b.calibration = map[string]*estimateCalibration{}
	}
	key := calibrationKey(provider, model)
	entry := b.calibration[key]
	if entry == nil {
		entry = &estimateCalibration{}
		b.calibration[key] = entry
	}
	entry.observe(estimate, actual)
}

// calibrationFor returns the measurement for this request's provider and model,
// falling back to the provider's own history when this model has none yet.
func (b *builder) calibrationFor() *estimateCalibration {
	if b.calibration == nil {
		return nil
	}
	if entry := b.calibration[calibrationKey(b.provider, b.request.Model.ID)]; entry != nil {
		return entry
	}
	return b.calibration[calibrationKey(b.provider, "")]
}

// reportedGrowthTokens converts growth between two estimates into the tokens
// the provider would report for it, so W compares like with like across
// providers: Claude reports 1.45 times the estimate, Sol 1.15. The fixed part
// cancels in the difference, so only the ratio applies. Before a session
// measures its provider the ratio is 1 and the growth is unchanged.
func (b *builder) reportedGrowthTokens(growth int64) int64 {
	if growth <= 0 {
		return growth
	}
	ratio := 1.0
	if entry := b.calibrationFor(); entry != nil {
		_, ratio = entry.model()
	}
	return int64(math.Round(float64(growth) * ratio))
}

// rebuildSizingTarget is the estimate-side size that lands the provider's
// reported input near the configured rebuild target.
func (b *builder) rebuildSizingTarget(target, headTokens int64) int64 {
	fixed, ratio := 0.0, 1.0
	if entry := b.calibrationFor(); entry != nil {
		fixed, ratio = entry.model()
	}
	if fixed == 0 && ratio == 1 {
		return target
	}
	size := int64(math.Floor((float64(target) - fixed) / ratio))
	if size <= 0 {
		return target // an unusable fit keeps today's target
	}
	return max(headTokens+1, size)
}
