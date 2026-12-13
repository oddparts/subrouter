package proxy

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"math"
)

type v2CalibrationFit struct {
	rates, largest [4]float64
	confidence     string
	revision       string
}

func (f v2CalibrationFit) estimate(tokens [4]float64) (float64, bool) {
	for i, count := range tokens {
		if count > f.largest[i] {
			return 0, false
		}
	}
	amount := v2CalibrationDot(tokens, f.rates)
	return amount, amount >= 0 && amount < 100
}

func v2CalibrationDot(a, b [4]float64) float64 {
	return a[0]*b[0] + a[1]*b[1] + a[2]*b[2] + a[3]*b[3]
}

func fitV2Calibration(samples []v2CalibrationSample) v2CalibrationFit {
	if len(samples) < 16 {
		return v2CalibrationFit{}
	}
	for i, sample := range samples {
		if !validV2CalibrationSample(sample) || (i > 0 && sample.At.Before(samples[i-1].At)) {
			return v2CalibrationFit{}
		}
	}
	// Hold out the newest quarter so a change in provider charges can defeat a fit.
	n := len(samples) * 3 / 4
	train, holdout := samples[:n], samples[n:]
	rates, largest, ok := fitV2CalibrationRates(train)
	if !ok {
		return v2CalibrationFit{}
	}
	var calls int
	var total float64
	for _, sample := range train {
		calls += sample.Calls
		total += sample.Debit
	}
	baseline := total / float64(calls)
	var predictedError, baselineError float64
	for _, sample := range holdout {
		predicted := v2CalibrationDot(sample.Tokens, rates)
		residual := math.Abs(predicted - sample.Debit)
		// Subtracting two rounded counters can introduce a full quantum of error.
		if residual > v2CalibrationQuantum {
			return v2CalibrationFit{}
		}
		for i, count := range sample.Tokens {
			if count > 0 && largest[i] == 0 {
				return v2CalibrationFit{}
			}
		}
		predictedError += residual
		baselineError += math.Abs(baseline*float64(sample.Calls) - sample.Debit)
	}
	meanError := predictedError / float64(len(holdout))
	if meanError > v2CalibrationQuantum/2 || predictedError >= 0.8*baselineError ||
		baselineError-predictedError < 0.1*v2CalibrationQuantum*float64(len(holdout)) {
		return v2CalibrationFit{}
	}
	rateJSON, err := json.Marshal(rates)
	if err != nil {
		return v2CalibrationFit{}
	}
	digest := sha256.Sum256(rateJSON)
	confidence := "medium"
	if len(holdout) >= 12 && meanError <= v2CalibrationQuantum/4 {
		confidence = "high"
	}
	return v2CalibrationFit{rates, largest, confidence, hex.EncodeToString(digest[:8])}
}

func validV2CalibrationSample(s v2CalibrationSample) bool {
	if s.At.IsZero() || s.Calls < 1 || s.Calls > v2CalibrationMaxCalls || !(s.Debit >= 0 && s.Debit < 100) {
		return false
	}
	var any bool
	for i, v := range s.Tokens {
		largest := s.Largest[i]
		if !(largest >= 0 && largest <= 1e9 && v >= largest && v <= largest*float64(s.Calls)) {
			return false
		}
		any = any || v > 0
	}
	return any
}

func fitV2CalibrationRates(samples []v2CalibrationSample) (rates, largest [4]float64, ok bool) {
	var scale [4]float64
	var supported uint
	for _, sample := range samples {
		for i, count := range sample.Tokens {
			scale[i] = max(scale[i], count)
			largest[i] = max(largest[i], sample.Largest[i])
			if count > 0 {
				supported |= 1 << i
			}
		}
	}
	var gram [4][4]float64
	var cross [4]float64
	for _, sample := range samples {
		var normalized [4]float64
		for i, count := range sample.Tokens {
			if scale[i] > 0 {
				normalized[i] = count / scale[i]
			}
		}
		for i, value := range normalized {
			cross[i] += value * sample.Debit
			for j, other := range normalized {
				gram[i][j] += value * other
			}
		}
	}
	if _, identifiable := v2CalibrationSolve(gram, cross, supported); !identifiable {
		return rates, largest, false
	}
	bestError := math.Inf(1)
	// Four features permit checking every nonnegative least-squares active set.
	for mask := supported; mask != 0; mask = (mask - 1) & supported {
		candidate, solved := v2CalibrationSolve(gram, cross, mask)
		if !solved {
			continue
		}
		positive := true
		for i, value := range candidate {
			positive = positive && value >= 0
			if scale[i] > 0 {
				candidate[i] = value / scale[i]
			}
		}
		if !positive {
			continue
		}
		var squaredError float64
		for _, sample := range samples {
			residual := v2CalibrationDot(sample.Tokens, candidate) - sample.Debit
			squaredError += residual * residual
		}
		if squaredError < bestError {
			bestError, rates = squaredError, candidate
		}
	}
	return rates, largest, bestError <= v2CalibrationQuantum*v2CalibrationQuantum*float64(len(samples))
}

func v2CalibrationSolve(gram [4][4]float64, cross [4]float64, mask uint) ([4]float64, bool) {
	var active []int
	for i := range 4 {
		if mask&(1<<i) != 0 {
			active = append(active, i)
		}
	}
	for _, i := range active {
		// A tiny pivot means the observed token mix cannot identify the rates.
		if gram[i][i] < 0.01 {
			return [4]float64{}, false
		}
		for _, j := range active {
			if i == j {
				continue
			}
			factor := gram[j][i] / gram[i][i]
			for _, k := range active {
				gram[j][k] -= factor * gram[i][k]
			}
			cross[j] -= factor * cross[i]
		}
	}
	var solution [4]float64
	for _, i := range active {
		solution[i] = cross[i] / gram[i][i]
	}
	return solution, len(active) > 0
}
