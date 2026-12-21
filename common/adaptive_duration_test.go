package common

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

func TestAdaptiveDuration_UnmarshalYAML(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		input   string
		want    AdaptiveDuration
		wantErr bool
	}{
		{
			name:  "scalar string sets Base only",
			input: `caps: 500ms`,
			want:  AdaptiveDuration{Base: Duration(500 * time.Millisecond)},
		},
		{
			name:  "scalar number sets Base in milliseconds",
			input: `caps: 250`,
			want:  AdaptiveDuration{Base: Duration(250 * time.Millisecond)},
		},
		{
			name: "object with quantile + bounds",
			input: `caps:
  quantile: 0.5
  min: 5ms
  max: 1s`,
			want: AdaptiveDuration{
				Quantile: 0.5,
				Min:      Duration(5 * time.Millisecond),
				Max:      Duration(1 * time.Second),
			},
		},
		{
			name: "object with all four fields",
			input: `caps:
  base: 100ms
  quantile: 0.9
  min: 50ms
  max: 2s`,
			want: AdaptiveDuration{
				Base:     Duration(100 * time.Millisecond),
				Quantile: 0.9,
				Min:      Duration(50 * time.Millisecond),
				Max:      Duration(2 * time.Second),
			},
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var wrapper struct {
				Caps AdaptiveDuration `yaml:"caps"`
			}
			err := yaml.Unmarshal([]byte(tc.input), &wrapper)
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, wrapper.Caps)
		})
	}
}

func TestAdaptiveDuration_UnmarshalJSON(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		input   string
		want    AdaptiveDuration
		wantErr bool
	}{
		{
			name:  "string scalar",
			input: `"750ms"`,
			want:  AdaptiveDuration{Base: Duration(750 * time.Millisecond)},
		},
		{
			name:  "number scalar (ms)",
			input: `1000`,
			want:  AdaptiveDuration{Base: Duration(1 * time.Second)},
		},
		{
			name:  "object",
			input: `{"base": "100ms", "quantile": 0.5, "min": "5ms", "max": "1s"}`,
			want: AdaptiveDuration{
				Base:     Duration(100 * time.Millisecond),
				Quantile: 0.5,
				Min:      Duration(5 * time.Millisecond),
				Max:      Duration(1 * time.Second),
			},
		},
		{
			name:  "null is no-op",
			input: `null`,
			want:  AdaptiveDuration{},
		},
		{
			name:    "invalid string fails",
			input:   `"not-a-duration"`,
			wantErr: true,
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var got AdaptiveDuration
			err := got.UnmarshalJSON([]byte(tc.input))
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

// fakeQuantile is a test stub for QuantileTracker.
type fakeQuantile struct{ val time.Duration }

func (f *fakeQuantile) Add(_ float64)                       {}
func (f *fakeQuantile) GetQuantile(_ float64) time.Duration { return f.val }
func (f *fakeQuantile) Reset()                              {}

func TestAdaptiveDuration_Resolve(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		spec *AdaptiveDuration
		qt   QuantileTracker
		want time.Duration
	}{
		{
			name: "nil spec returns 0",
			spec: nil,
			want: 0,
		},
		{
			name: "zero spec returns 0",
			spec: &AdaptiveDuration{},
			want: 0,
		},
		{
			name: "static base only",
			spec: &AdaptiveDuration{Base: Duration(200 * time.Millisecond)},
			want: 200 * time.Millisecond,
		},
		{
			name: "quantile with data uses quantile value",
			spec: &AdaptiveDuration{Quantile: 0.5, Min: Duration(5 * time.Millisecond), Max: Duration(1 * time.Second)},
			qt:   &fakeQuantile{val: 100 * time.Millisecond},
			want: 100 * time.Millisecond,
		},
		{
			name: "quantile cold start falls back to min",
			spec: &AdaptiveDuration{Quantile: 0.5, Min: Duration(5 * time.Millisecond), Max: Duration(1 * time.Second)},
			qt:   &fakeQuantile{val: 0},
			want: 5 * time.Millisecond,
		},
		{
			name: "quantile nil tracker falls back to min",
			spec: &AdaptiveDuration{Quantile: 0.5, Min: Duration(5 * time.Millisecond), Max: Duration(1 * time.Second)},
			qt:   nil,
			want: 5 * time.Millisecond,
		},
		{
			name: "base + quantile additive",
			spec: &AdaptiveDuration{Base: Duration(100 * time.Millisecond), Quantile: 0.5, Max: Duration(1 * time.Second)},
			qt:   &fakeQuantile{val: 200 * time.Millisecond},
			want: 300 * time.Millisecond,
		},
		{
			name: "max clamps high values",
			spec: &AdaptiveDuration{Quantile: 0.99, Min: Duration(5 * time.Millisecond), Max: Duration(1 * time.Second)},
			qt:   &fakeQuantile{val: 5 * time.Second},
			want: 1 * time.Second,
		},
		{
			// A quantile sitting exactly at Max (e.g. a window of censored
			// samples recorded at Max) plus Base overshoots Max before the
			// clamp; the result must still be exactly Max.
			name: "base + quantile at max clamps to max",
			spec: &AdaptiveDuration{Base: Duration(100 * time.Millisecond), Quantile: 0.99, Max: Duration(1 * time.Second)},
			qt:   &fakeQuantile{val: 1 * time.Second},
			want: 1 * time.Second,
		},
		{
			// Static specs (Quantile == 0) return Base unchanged — Min/Max
			// don't apply. This preserves legacy hedge/timeout semantics:
			// `delay: 10ms` means exactly 10ms even if a Min default exists.
			name: "static base ignores min clamp",
			spec: &AdaptiveDuration{Base: Duration(2 * time.Millisecond), Min: Duration(10 * time.Millisecond)},
			want: 2 * time.Millisecond,
		},
		{
			// When Quantile > 0, the Min floors the (base + adaptive) sum.
			name: "min clamps adaptive value",
			spec: &AdaptiveDuration{Quantile: 0.5, Min: Duration(10 * time.Millisecond)},
			qt:   &fakeQuantile{val: 2 * time.Millisecond},
			want: 10 * time.Millisecond,
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := tc.spec.Resolve(tc.qt)
			assert.Equal(t, tc.want, got)
		})
	}
}

// A policy's own delay under a quantile default, as the network and upstream
// failsafe merge resolves it with a warm p95 of 2s.
func TestAdaptiveDuration_PolicyDelayUnderQuantileDefault(t *testing.T) {
	t.Parallel()
	def := func() *AdaptiveDuration {
		return &AdaptiveDuration{Quantile: 0.95, Min: Duration(500 * time.Millisecond), Max: Duration(10 * time.Second)}
	}
	p95 := &fakeQuantile{val: 2 * time.Second}
	ms := func(n int) Duration { return Duration(time.Duration(n) * time.Millisecond) }

	cases := []struct {
		name string
		own  *AdaptiveDuration
		want time.Duration
	}{
		{"plain base stays exact", &AdaptiveDuration{Base: ms(100)}, 100 * time.Millisecond},
		{"base with bounds stays exact", &AdaptiveDuration{Base: ms(100), Max: ms(300)}, 100 * time.Millisecond},
		{"bounds only keep the default quantile", &AdaptiveDuration{Min: ms(100), Max: ms(100)}, 100 * time.Millisecond},
		{"own quantile keeps the default bounds", &AdaptiveDuration{Quantile: 0.5}, 2 * time.Second},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := &HedgePolicyConfig{Delay: tc.own.Copy()}
			require.NoError(t, h.SetDefaults(&HedgePolicyConfig{MaxCount: 1, Delay: def()}))
			assert.Equal(t, tc.want, h.Delay.Resolve(p95), "hedge delay")

			to := &TimeoutPolicyConfig{Duration: tc.own.Copy()}
			require.NoError(t, to.SetDefaults(&TimeoutPolicyConfig{Duration: def()}))
			assert.Equal(t, tc.want, to.Duration.Resolve(p95), "timeout")
		})
	}
}

func TestAdaptiveDuration_IsZero(t *testing.T) {
	t.Parallel()
	assert.True(t, (*AdaptiveDuration)(nil).IsZero())
	assert.True(t, (&AdaptiveDuration{}).IsZero())
	assert.False(t, (&AdaptiveDuration{Base: Duration(1)}).IsZero())
	assert.False(t, (&AdaptiveDuration{Quantile: 0.5}).IsZero())
	assert.False(t, (&AdaptiveDuration{Min: Duration(1)}).IsZero())
	assert.False(t, (&AdaptiveDuration{Max: Duration(1)}).IsZero())
}

func TestAdaptiveDuration_Copy(t *testing.T) {
	t.Parallel()
	orig := &AdaptiveDuration{Base: Duration(100 * time.Millisecond), Quantile: 0.5}
	copied := orig.Copy()
	assert.Equal(t, orig, copied)
	copied.Base = Duration(999 * time.Millisecond)
	assert.NotEqual(t, orig.Base, copied.Base)
	assert.Nil(t, (*AdaptiveDuration)(nil).Copy())
}
