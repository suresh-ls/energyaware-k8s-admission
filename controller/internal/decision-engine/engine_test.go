package decisionengine

import (
	"context"
	"errors"
	"math"
	"sync"
	"testing"
	"time"

	"github.com/suresh-ls/energyaware-k8s-admission/controller/internal/signals"
)

type fakeSignals struct {
	current      signals.SignalSet
	forecasts    map[string][]signals.Signal
	currentErr   error
	forecastErrs map[string]error
}

func TestEvaluateRejectsMalformedCurrentSignals(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	tests := []struct {
		name   string
		change func(*signals.SignalSet)
	}{
		{"missing carbon provider", func(s *signals.SignalSet) { s.Carbon.Provider = "" }},
		{"missing cost provider", func(s *signals.SignalSet) { s.Cost.Provider = "" }},
		{"missing cost unit", func(s *signals.SignalSet) { s.Cost.Unit = "" }},
		{"missing demand timestamp", func(s *signals.SignalSet) { s.DemandCap.Timestamp = time.Time{} }},
		{"missing carbon timestamp", func(s *signals.SignalSet) { s.Carbon.Timestamp = time.Time{} }},
		{"expired carbon", func(s *signals.SignalSet) { s.Carbon.ValidUntil = now }},
		{"unknown carbon quality", func(s *signals.SignalSet) { s.Carbon.Quality = "unknown" }},
		{"stale carbon quality", func(s *signals.SignalSet) { s.Carbon.Quality = "STALE" }},
		{"wrong carbon unit", func(s *signals.SignalSet) { s.Carbon.Unit = "mgCO2/kWh" }},
		{"forecast passed as current", func(s *signals.SignalSet) { s.Carbon.IsForecast = true }},
		{"future demand timestamp", func(s *signals.SignalSet) { s.DemandCap.Timestamp = now.Add(time.Minute) }},
		{"future collection time", func(s *signals.SignalSet) { s.Cost.CollectedAt = now.Add(2 * time.Minute) }},
		{"negative cost", func(s *signals.SignalSet) { s.Cost.Value = -1 }},
		{"NaN current cost", func(s *signals.SignalSet) { s.Cost.Value = math.NaN() }},
		{"infinite current carbon", func(s *signals.SignalSet) { s.Carbon.Value = math.Inf(1) }},
		{"negative infinite current carbon", func(s *signals.SignalSet) { s.Carbon.Value = math.Inf(-1) }},
		{"invalid demand cap", func(s *signals.SignalSet) { s.DemandCap.Cap = math.Inf(1) }},
		{"invalid demand utilization", func(s *signals.SignalSet) { s.DemandCap.Utilization = math.NaN() }},
		{"negative infinite demand value", func(s *signals.SignalSet) { s.DemandCap.Value = math.Inf(-1) }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			current := validSignalSet(now)
			tc.change(&current)
			if err := validateSignalSet(current, "IN-SO", now); err == nil {
				t.Fatal("expected current signal validation error")
			}
		})
	}
}

func TestValidateSignalSetAcceptsProviderQualities(t *testing.T) {
	now := time.Now().UTC()
	tests := []struct {
		name   string
		change func(*signals.SignalSet)
	}{
		{"cached carbon", func(s *signals.SignalSet) { s.Carbon.Quality = "CACHED" }},
		{"possibly stale but unexpired cost", func(s *signals.SignalSet) { s.Cost.Quality = "possibly_stale" }},
		{"cached cost", func(s *signals.SignalSet) { s.Cost.Quality = "CACHED" }},
		{"simulated demand", func(s *signals.SignalSet) { s.DemandCap.Quality = "simulated" }},
		{"cached demand", func(s *signals.SignalSet) { s.DemandCap.Quality = "CACHED" }},
		{"demand in watts", func(s *signals.SignalSet) { s.DemandCap.Unit = "W" }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			current := validSignalSet(now)
			tc.change(&current)
			if err := validateSignalSet(current, "IN-SO", now); err != nil {
				t.Fatalf("rejected supported signal: %v", err)
			}
		})
	}
}

func (f *fakeSignals) GetSignals(context.Context, string) (signals.SignalSet, error) {
	return f.current, f.currentErr
}

func (f *fakeSignals) GetForecastSignals(
	_ context.Context,
	req signals.SignalRequest,
	_ time.Duration,
) ([]signals.Signal, error) {
	if err := f.forecastErrs[req.SignalType]; err != nil {
		return nil, err
	}
	return f.forecasts[req.SignalType], nil
}

func validSignalSet(now time.Time) signals.SignalSet {
	return signals.SignalSet{
		Carbon: signals.Signal{
			SignalType:  signals.SignalTypeCarbon,
			Provider:    "test-carbon",
			Region:      "IN-SO",
			Value:       500,
			Unit:        "gCO2eq/kWh",
			Timestamp:   now,
			CollectedAt: now,
			ValidUntil:  now.Add(time.Hour),
			Quality:     "FRESH",
		},
		Cost: signals.Signal{
			SignalType:  signals.SignalTypeCost,
			Provider:    "test-cost",
			Region:      signals.RegionAllIndia,
			Value:       8,
			Unit:        "INR/kWh",
			Timestamp:   now,
			CollectedAt: now,
			ValidUntil:  now.Add(15 * time.Minute),
			Quality:     "reported",
		},
		DemandCap: signals.Signal{
			SignalType:  signals.SignalTypeDemandCap,
			Provider:    "kepler",
			Region:      "IN-SO",
			Value:       60,
			Unit:        "kW",
			Cap:         100,
			Utilization: 0.6,
			Status:      "WITHIN_CAP",
			Timestamp:   now,
			CollectedAt: now,
			ValidUntil:  now.Add(time.Minute),
			IsForecast:  false,
			Quality:     "FRESH",
		},
	}
}

func testWorkload(now time.Time) WorkloadRequest {
	return WorkloadRequest{
		Name:              "train",
		Namespace:         "default",
		Region:            "IN-SO",
		Priority:          10,
		ExpectedRuntime:   time.Hour,
		Deadline:          now.Add(8 * time.Hour),
		MaxDelay:          4 * time.Hour,
		EstimatedEnergyWh: 200,
	}
}

func newTestEngine(t *testing.T, f *fakeSignals, now time.Time) *Engine {
	t.Helper()

	e, err := NewEngine(f, DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}

	e.clock = func() time.Time { return now }
	return e
}

func TestEvaluateRunsWhenForecastUnavailable(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	f := &fakeSignals{
		current: validSignalSet(now),
		forecastErrs: map[string]error{
			signals.SignalTypeCarbon: errors.New("no forecast"),
		},
	}

	d, err := newTestEngine(t, f, now).Evaluate(context.Background(), testWorkload(now))
	if err != nil {
		t.Fatal(err)
	}
	if d.Action != ActionRun {
		t.Fatalf("got %s, want RUN", d.Action)
	}
	if d.Metadata["forecast"] != "unavailable; current option selected" {
		t.Fatalf("unexpected forecast metadata: %q", d.Metadata["forecast"])
	}
}

func TestEvaluateReturnsContextCancellation(t *testing.T) {
	now := time.Now()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	f := &fakeSignals{current: validSignalSet(now)}
	_, err := newTestEngine(t, f, now).Evaluate(ctx, testWorkload(now))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v, want context canceled", err)
	}
}

func TestEvaluateWaitsForBetterForecastWindow(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	current := validSignalSet(now)
	current.Carbon.Value = 900
	current.Cost.Value = 90

	futureTime := now.Add(2 * time.Hour)

	lowCarbon := current.Carbon
	lowCarbon.Value = 50
	lowCarbon.Timestamp = futureTime
	lowCarbon.IsForecast = true
	lowCarbon.ValidUntil = now.Add(5 * time.Hour)

	lowCost := current.Cost
	lowCost.Region = signals.RegionAllIndia
	lowCost.Value = 1
	lowCost.Quality = "forecast"
	lowCost.Timestamp = time.Date(
		futureTime.UTC().Year(),
		futureTime.UTC().Month(),
		futureTime.UTC().Day(),
		0,
		0,
		0,
		0,
		time.UTC,
	)
	lowCost.IsForecast = true
	lowCost.ValidUntil = now.Add(5 * time.Hour)

	futureDemand := current.DemandCap
	futureDemand.Value = 60
	futureDemand.Cap = 100
	futureDemand.Utilization = 0.6
	futureDemand.Status = "WITHIN_CAP"
	futureDemand.Timestamp = futureTime
	futureDemand.CollectedAt = now
	futureDemand.ValidUntil = now.Add(5 * time.Hour)
	futureDemand.IsForecast = true
	futureDemand.Quality = "FRESH"

	f := &fakeSignals{
		current: current,
		forecasts: map[string][]signals.Signal{
			signals.SignalTypeCarbon:    {lowCarbon},
			signals.SignalTypeCost:      {lowCost},
			signals.SignalTypeDemandCap: {futureDemand},
		},
		forecastErrs: map[string]error{},
	}

	d, err := newTestEngine(t, f, now).Evaluate(context.Background(), testWorkload(now))
	if err != nil {
		t.Fatal(err)
	}
	if d.Action != ActionWait {
		t.Fatalf("got %s (%s), want WAIT", d.Action, d.Reason)
	}
	if d.RequeueAfter != 2*time.Hour {
		t.Fatalf("requeue=%s, want 2h", d.RequeueAfter)
	}
	if !d.Selected.StartTime.Equal(futureTime) {
		t.Fatalf("selected start=%s, want %s", d.Selected.StartTime, futureTime)
	}
}

func TestEvaluateDoesNotWaitForInsufficientImprovement(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	current := validSignalSet(now)

	futureTime := now.Add(time.Hour)

	futureCarbon := current.Carbon
	futureCarbon.Value = current.Carbon.Value * 0.98
	futureCarbon.Timestamp = futureTime
	futureCarbon.IsForecast = true
	futureCarbon.ValidUntil = now.Add(5 * time.Hour)

	futureCost := current.Cost
	futureCost.Value = current.Cost.Value * 0.98
	futureCost.Quality = "forecast"
	futureCost.Timestamp = time.Date(
		futureTime.Year(),
		futureTime.Month(),
		futureTime.Day(),
		0,
		0,
		0,
		0,
		time.UTC,
	)
	futureCost.IsForecast = true
	futureCost.ValidUntil = now.Add(5 * time.Hour)

	f := &fakeSignals{
		current: current,
		forecasts: map[string][]signals.Signal{
			signals.SignalTypeCarbon: {futureCarbon},
			signals.SignalTypeCost:   {futureCost},
		},
		forecastErrs: map[string]error{},
	}

	d, err := newTestEngine(t, f, now).Evaluate(context.Background(), testWorkload(now))
	if err != nil {
		t.Fatal(err)
	}
	if d.Action != ActionRun {
		t.Fatalf("got %s, want RUN", d.Action)
	}
}

func TestEvaluateRejectsExpiredDeadlines(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	for _, deadline := range []time.Time{now.Add(-time.Second), now} {
		t.Run(deadline.String(), func(t *testing.T) {
			d, err := newTestEngine(t, &fakeSignals{}, now).Evaluate(
				context.Background(),
				WorkloadRequest{
					Name: "train", Namespace: "default", Region: "IN-SO",
					ExpectedRuntime: time.Hour, Deadline: deadline,
					MaxDelay: time.Hour, EstimatedEnergyWh: 200,
				},
			)
			if err != nil {
				t.Fatal(err)
			}
			if d.Action != ActionReject {
				t.Fatalf("got %s, want REJECT", d.Action)
			}
		})
	}
}

func TestEvaluateWaitsWhenDemandCapExceeded(t *testing.T) {
	now := time.Now()
	s := validSignalSet(now)
	s.DemandCap.Utilization = 1.1
	s.DemandCap.Status = "EXCEEDED"
	s.DemandCap.Value = 110

	f := &fakeSignals{current: s}
	d, err := newTestEngine(t, f, now).Evaluate(context.Background(), testWorkload(now))
	if err != nil {
		t.Fatal(err)
	}
	if d.Action != ActionWait {
		t.Fatalf("got %s, want WAIT", d.Action)
	}
	if d.RequeueAfter != DefaultConfig().DefaultRequeueAfter {
		t.Fatalf("requeue=%s, want %s", d.RequeueAfter, DefaultConfig().DefaultRequeueAfter)
	}
}

func TestEvaluateRejectsOnDemandBreachWhenDeadlineIsInfeasible(t *testing.T) {
	now := time.Now()
	s := validSignalSet(now)
	s.DemandCap.Utilization = 1.1
	s.DemandCap.Status = "EXCEEDED"
	s.DemandCap.Value = 110

	f := &fakeSignals{current: s}
	w := testWorkload(now)
	w.Deadline = now.Add(30 * time.Minute)

	d, err := newTestEngine(t, f, now).Evaluate(context.Background(), w)
	if err != nil {
		t.Fatal(err)
	}
	if d.Action != ActionReject {
		t.Fatalf("got %s, want REJECT", d.Action)
	}
}

func TestEvaluateRunsWhenDeadlineCannotAccommodateWait(t *testing.T) {
	now := time.Now()
	f := &fakeSignals{
		current: validSignalSet(now),
	}

	w := testWorkload(now)
	w.Deadline = now.Add(30 * time.Minute)

	d, err := newTestEngine(t, f, now).Evaluate(context.Background(), w)
	if err != nil {
		t.Fatal(err)
	}
	if d.Action != ActionRun {
		t.Fatalf("got %s, want RUN", d.Action)
	}
}

func TestEvaluateRunsImmediatelyWhenMaxDelayIsZero(t *testing.T) {
	now := time.Now()
	f := &fakeSignals{current: validSignalSet(now)}
	w := testWorkload(now)
	w.MaxDelay = 0

	d, err := newTestEngine(t, f, now).Evaluate(context.Background(), w)
	if err != nil {
		t.Fatal(err)
	}
	if d.Action != ActionRun {
		t.Fatalf("got %s, want RUN", d.Action)
	}
}

func TestEvaluateAcceptsAllIndiaRegionAlias(t *testing.T) {
	now := time.Now()
	current := validSignalSet(now)
	current.Carbon.Region = signals.RegionAllIndia
	current.Cost.Region = signals.RegionAllIndia
	current.DemandCap.Region = signals.RegionAllIndia

	f := &fakeSignals{
		current: current,
	}

	w := testWorkload(now)
	w.Region = "All India"

	d, err := newTestEngine(t, f, now).Evaluate(context.Background(), w)
	if err != nil {
		t.Fatal(err)
	}
	if d.Region != signals.RegionAllIndia {
		t.Fatalf("got region %q, want %q", d.Region, signals.RegionAllIndia)
	}
}

func TestEvaluateRejectsWrongSignalRegion(t *testing.T) {
	now := time.Now()
	current := validSignalSet(now)
	current.Cost.Region = "IN-WEST"

	f := &fakeSignals{current: current}
	_, err := newTestEngine(t, f, now).Evaluate(
		context.Background(),
		testWorkload(now),
	)
	if err == nil {
		t.Fatal("expected region validation error")
	}
}

func TestEvaluateRejectsInvalidDemandUtilization(t *testing.T) {
	now := time.Now()
	current := validSignalSet(now)
	current.DemandCap.Utilization = 0.9

	f := &fakeSignals{current: current}
	_, err := newTestEngine(t, f, now).Evaluate(
		context.Background(),
		testWorkload(now),
	)
	if err == nil {
		t.Fatal("expected demand utilization validation error")
	}
}

func TestEvaluateRejectsExpiredCurrentSignal(t *testing.T) {
	now := time.Now()
	current := validSignalSet(now)
	current.Cost.ValidUntil = now

	f := &fakeSignals{current: current}
	_, err := newTestEngine(t, f, now).Evaluate(
		context.Background(),
		testWorkload(now),
	)
	if err == nil {
		t.Fatal("expected expired signal error")
	}
}

func TestEvaluateRejectsMissingEnergyEstimate(t *testing.T) {
	now := time.Now()
	f := &fakeSignals{
		current: validSignalSet(now),
	}

	w := testWorkload(now)
	w.EstimatedEnergyWh = 0

	if _, err := newTestEngine(t, f, now).Evaluate(context.Background(), w); err == nil {
		t.Fatal("expected validation error")
	}
}

func TestConfigRejectsWeightsNotSummingToOne(t *testing.T) {
	c := DefaultConfig()
	c.Weights.Delay = 0.5

	if err := c.Validate(); err == nil {
		t.Fatal("expected invalid weight error")
	}
}

func TestConfigRejectsNonFiniteBounds(t *testing.T) {
	c := DefaultConfig()
	c.Bounds.MaxEnergyWh = 0

	if err := c.Validate(); err == nil {
		t.Fatal("expected invalid bound error")
	}
}

func TestDemandCapExceededUsesStatus(t *testing.T) {
	if !demandCapExceeded(0.5, "EXCEEDED") {
		t.Fatal("expected EXCEEDED status to trigger demand-cap constraint")
	}
}

func TestDemandCapExceededUsesUtilization(t *testing.T) {
	if demandCapExceeded(1.0, "WITHIN_CAP") {
		t.Fatal("exactly-full demand cap must remain within the cap")
	}
	if !demandCapExceeded(1.01, "WITHIN_CAP") {
		t.Fatal("utilization above 1.0 must trigger the demand-cap constraint")
	}
}

func TestEvaluateSkipsForecastThatDoesNotCoverExecutionWindow(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	current := validSignalSet(now)
	futureTime := now.Add(2 * time.Hour)

	futureCarbon := current.Carbon
	futureCarbon.Value = 10
	futureCarbon.Timestamp = futureTime
	futureCarbon.IsForecast = true
	futureCarbon.ValidUntil = futureTime.Add(30 * time.Minute) // shorter than 1h runtime

	futureCost := current.Cost
	futureCost.Value = 1
	futureCost.Timestamp = futureTime
	futureCost.IsForecast = true
	futureCost.ValidUntil = futureTime.Add(30 * time.Minute)

	futureDemand := current.DemandCap
	futureDemand.Timestamp = futureTime
	futureDemand.CollectedAt = now
	futureDemand.ValidUntil = futureTime.Add(30 * time.Minute)
	futureDemand.IsForecast = true
	futureDemand.Quality = "FRESH"

	f := &fakeSignals{
		current: current,
		forecasts: map[string][]signals.Signal{
			signals.SignalTypeCarbon:    {futureCarbon},
			signals.SignalTypeCost:      {futureCost},
			signals.SignalTypeDemandCap: {futureDemand},
		},
		forecastErrs: map[string]error{},
	}

	d, err := newTestEngine(t, f, now).Evaluate(context.Background(), testWorkload(now))
	if err != nil {
		t.Fatal(err)
	}
	if d.Action != ActionRun {
		t.Fatalf("got %s, want RUN because the forecast does not cover the full runtime", d.Action)
	}
}

func TestEvaluateRunsCurrentWhenDemandForecastUnavailable(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	current := validSignalSet(now)
	futureTime := now.Add(2 * time.Hour)

	futureCarbon := current.Carbon
	futureCarbon.Value = 10
	futureCarbon.Timestamp = futureTime
	futureCarbon.IsForecast = true
	futureCarbon.ValidUntil = now.Add(5 * time.Hour)

	futureCost := current.Cost
	futureCost.Value = 1
	futureCost.Timestamp = futureTime
	futureCost.IsForecast = true
	futureCost.ValidUntil = now.Add(5 * time.Hour)

	f := &fakeSignals{
		current: current,
		forecasts: map[string][]signals.Signal{
			signals.SignalTypeCarbon: {futureCarbon},
			signals.SignalTypeCost:   {futureCost},
		},
		forecastErrs: map[string]error{
			signals.SignalTypeDemandCap: errors.New("demand forecast unavailable"),
		},
	}

	d, err := newTestEngine(t, f, now).Evaluate(
		context.Background(),
		testWorkload(now),
	)
	if err != nil {
		t.Fatal(err)
	}

	if d.Action != ActionRun {
		t.Fatalf("got %s, want RUN when future demand cannot be evaluated", d.Action)
	}

	if d.Metadata["demand_forecast"] != "unavailable; future windows skipped" {
		t.Fatalf(
			"unexpected demand forecast metadata: %q",
			d.Metadata["demand_forecast"],
		)
	}
}

func TestDemandCapBoundaryIsConsistent(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	s := validSignalSet(now)
	s.DemandCap.Value = 100
	s.DemandCap.Cap = 100
	s.DemandCap.Utilization = 1
	s.DemandCap.Status = "WITHIN_CAP"

	if err := validateSignalSet(s, "IN-SO", now); err != nil {
		t.Fatalf("expected exactly-full demand cap to be valid: %v", err)
	}
	if demandCapExceeded(s.DemandCap.Utilization, s.DemandCap.Status) {
		t.Fatal("exactly-full demand cap must not block scheduling")
	}
}

func TestFutureDemandValidationIsForecastSpecific(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	start, end := now.Add(time.Hour), now.Add(2*time.Hour)
	valid := validSignalSet(now).DemandCap
	valid.Timestamp = start
	valid.CollectedAt = now
	valid.ValidUntil = end
	valid.IsForecast = true
	valid.Quality = "FRESH"

	if !futureDemandCoversWindow([]signals.Signal{valid}, "IN-SO", now, start, end) {
		t.Fatal("valid future demand forecast should cover its window")
	}
	currentObservation := valid
	currentObservation.IsForecast = false
	if futureDemandCoversWindow([]signals.Signal{currentObservation}, "IN-SO", now, start, end) {
		t.Fatal("current observation must not be used as a future forecast")
	}

	tests := []struct {
		name   string
		change func(*signals.Signal)
	}{
		{"missing provider", func(s *signals.Signal) { s.Provider = "" }},
		{"wrong region", func(s *signals.Signal) { s.Region = "IN-WEST" }},
		{"wrong unit", func(s *signals.Signal) { s.Unit = "percent" }},
		{"missing collection time", func(s *signals.Signal) { s.CollectedAt = time.Time{} }},
		{"unknown quality", func(s *signals.Signal) { s.Quality = "unknown" }},
		{"NaN value", func(s *signals.Signal) { s.Value = math.NaN() }},
		{"negative infinite value", func(s *signals.Signal) { s.Value = math.Inf(-1) }},
		{"infinite cap", func(s *signals.Signal) { s.Cap = math.Inf(1) }},
		{"zero cap", func(s *signals.Signal) { s.Cap = 0 }},
		{"mismatched utilization", func(s *signals.Signal) { s.Utilization = .9 }},
		{"infinite utilization", func(s *signals.Signal) { s.Utilization = math.Inf(1) }},
		{"invalid status", func(s *signals.Signal) { s.Status = "UNKNOWN" }},
		{"stale quality", func(s *signals.Signal) { s.Quality = "STALE" }},
		{"expired forecast", func(s *signals.Signal) { s.ValidUntil = now }},
		{"above-cap forecast", func(s *signals.Signal) {
			s.Value = 110
			s.Utilization = 1.1
			s.Status = "EXCEEDED"
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			forecast := valid
			tc.change(&forecast)
			if futureDemandCoversWindow([]signals.Signal{forecast}, "IN-SO", now, start, end) {
				t.Fatal("invalid future demand forecast was trusted")
			}
		})
	}
}

func TestEvaluateWaitsOrRejectsForExceededDemandWithinSchedulingBounds(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	tests := []struct {
		name             string
		deadlineSlack    time.Duration
		maxDelay         time.Duration
		wantAction       Action
		wantRequeueAfter time.Duration
	}{
		{"future start is feasible", time.Hour, time.Hour, ActionWait, 5 * time.Minute},
		{"deadline just before runtime", -time.Second, time.Minute, ActionReject, 0},
		{"deadline exactly at runtime", 0, time.Minute, ActionReject, 0},
		{"one second of deadline slack", time.Second, time.Minute, ActionWait, time.Second},
		{"waiting is forbidden", 2 * time.Hour, 0, ActionReject, 0},
		{"less than one second remains for retry", 500 * time.Millisecond, time.Minute, ActionReject, 0},
		{"1.5 seconds of deadline slack", 1500 * time.Millisecond, time.Minute, ActionWait, time.Second},
		{"2.5 seconds of deadline slack", 2500 * time.Millisecond, time.Minute, ActionWait, 2 * time.Second},
		{"retry limited by MaxDelay", 10 * time.Second, 2500 * time.Millisecond, ActionWait, 2 * time.Second},
		{"retry limited by deadline and runtime", 2500 * time.Millisecond, 10 * time.Second, ActionWait, 2 * time.Second},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			current := validSignalSet(now)
			current.DemandCap.Value = 110
			current.DemandCap.Utilization = 1.1
			current.DemandCap.Status = "EXCEEDED"
			w := testWorkload(now)
			w.Deadline = now.Add(w.ExpectedRuntime + tc.deadlineSlack)
			w.MaxDelay = tc.maxDelay
			d, err := newTestEngine(t, &fakeSignals{current: current}, now).Evaluate(context.Background(), w)
			if err != nil {
				t.Fatal(err)
			}
			if d.Action != tc.wantAction {
				t.Fatalf("got %s, want %s", d.Action, tc.wantAction)
			}
			if d.RequeueAfter != tc.wantRequeueAfter {
				t.Fatalf("requeue=%s, want %s", d.RequeueAfter, tc.wantRequeueAfter)
			}
			if d.Action == ActionWait {
				scheduledRetry := time.Duration(math.Ceil(d.RequeueAfter.Seconds())) * time.Second
				lastFeasibleStart := min(tc.maxDelay, tc.deadlineSlack)
				if scheduledRetry > lastFeasibleStart {
					t.Fatalf("scheduled retry %s exceeds last feasible start %s", scheduledRetry, lastFeasibleStart)
				}
			}
		})
	}
}

func TestConfigRejectsNegativePriorityRunThreshold(t *testing.T) {
	config := DefaultConfig()
	config.PriorityRunThreshold = -1
	if err := config.Validate(); err == nil {
		t.Fatal("expected negative priority threshold to be rejected")
	}
	config.PriorityRunThreshold = int32(1<<31 - 1)
	if err := config.Validate(); err != nil {
		t.Fatalf("maximum native threshold should be valid: %v", err)
	}
}

func TestValidateWorkloadAcceptsNativeInt32Priorities(t *testing.T) {
	now := time.Now()
	for _, priority := range []int32{int32(-1 << 31), -1, 0, int32(1<<31 - 1)} {
		workload := testWorkload(now)
		workload.Priority = priority
		if err := validateWorkload(workload); err != nil {
			t.Fatalf("priority %d rejected: %v", priority, err)
		}
	}
}

type cancelingForecastSource struct {
	*fakeSignals
	cancel context.CancelFunc
}

func (f *cancelingForecastSource) GetForecastSignals(
	ctx context.Context,
	req signals.SignalRequest,
	horizon time.Duration,
) ([]signals.Signal, error) {
	f.cancel()
	return nil, context.Canceled
}

func TestEvaluateReturnsCancellationDuringForecastRetrieval(t *testing.T) {
	now := time.Now().UTC()
	ctx, cancel := context.WithCancel(context.Background())
	source := &cancelingForecastSource{
		fakeSignals: &fakeSignals{current: validSignalSet(now)},
		cancel:      cancel,
	}
	engine := newTestEngine(t, source.fakeSignals, now)
	engine.signalSource = source

	_, err := engine.Evaluate(ctx, testWorkload(now))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v, want context cancellation", err)
	}
}

func TestEvaluateCanRunConcurrentlyWithImmutableSource(t *testing.T) {
	now := time.Now().UTC()
	engine := newTestEngine(t, &fakeSignals{current: validSignalSet(now)}, now)
	workload := testWorkload(now)
	const workers = 12
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			decision, err := engine.Evaluate(context.Background(), workload)
			if err != nil {
				errs <- err
				return
			}
			if decision.Action != ActionRun {
				errs <- errors.New("concurrent evaluation did not return RUN")
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
}

func TestForecastFailurePolicyCanWait(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	f := &fakeSignals{
		current: validSignalSet(now),
		forecastErrs: map[string]error{
			signals.SignalTypeCarbon: errors.New("no forecast"),
		},
	}

	config := DefaultConfig()
	config.ForecastFailurePolicy = ForecastFailureWait
	e, err := NewEngine(f, config)
	if err != nil {
		t.Fatal(err)
	}
	e.clock = func() time.Time { return now }

	d, err := e.Evaluate(context.Background(), testWorkload(now))
	if err != nil {
		t.Fatal(err)
	}
	if d.Action != ActionWait {
		t.Fatalf("got %s, want WAIT", d.Action)
	}
	if d.RequeueAfter != config.DefaultRequeueAfter {
		t.Fatalf("requeue=%s, want %s", d.RequeueAfter, config.DefaultRequeueAfter)
	}
}

func TestCostForecastFailureUsesCostReason(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	config := DefaultConfig()
	config.ForecastFailurePolicy = ForecastFailureWait
	engine, err := NewEngine(&fakeSignals{
		current: validSignalSet(now),
		forecastErrs: map[string]error{
			signals.SignalTypeCost: errors.New("cost provider unavailable"),
		},
	}, config)
	if err != nil {
		t.Fatal(err)
	}
	engine.clock = func() time.Time { return now }

	decision, err := engine.Evaluate(context.Background(), testWorkload(now))
	if err != nil {
		t.Fatal(err)
	}
	if decision.Action != ActionWait {
		t.Fatalf("got %s, want WAIT", decision.Action)
	}
	if decision.Reason != "cost forecast unavailable; waiting for forecast data" {
		t.Fatalf("got reason %q", decision.Reason)
	}
}
