package config

import (
	"fmt"
	"math"
	"strconv"
	"time"

	"github.com/hako/durafmt"
)

// maxMinutes is the largest number of minutes a time.Duration can hold.
const maxMinutes = math.MaxInt64 / int64(time.Minute)

// Duration is a wrapper for time.Duration to support yaml unmarshalling
type Duration time.Duration

// ToDuration converts Duration to time.Duration
func (c Duration) ToDuration() time.Duration {
	return time.Duration(c)
}

// IsAboveZero returns true if duration is strictly greater than zero.
func (c Duration) IsAboveZero() bool {
	return c.ToDuration() > 0
}

// IsAtLeastZero returns true if duration is greater or equal to zero.
func (c Duration) IsAtLeastZero() bool {
	return c.ToDuration() >= 0
}

// Seconds returns duration in seconds
func (c Duration) Seconds() float64 {
	return c.ToDuration().Seconds()
}

// SecondsU32 returns duration in seconds clamped to the uint32 range.
func (c Duration) SecondsU32() uint32 {
	seconds := c.ToDuration() / time.Second
	if seconds <= 0 {
		return 0
	}
	if int64(seconds) > int64(math.MaxUint32) {
		return math.MaxUint32
	}

	return uint32(uint64(seconds) & math.MaxUint32)
}

func validateDNSRecordTTL(name string, value Duration) error {
	if duration := value.ToDuration(); duration < 0 || int64(duration/time.Second) > int64(math.MaxUint32) {
		return fmt.Errorf("%s must be between 0s and %ds", name, uint32(math.MaxUint32))
	}

	return nil
}

// String implements `fmt.Stringer`
func (c Duration) String() string {
	return durafmt.Parse(c.ToDuration()).String()
}

// UnmarshalText implements `encoding.TextUnmarshaler`.
func (c *Duration) UnmarshalText(data []byte) error {
	input := string(data)

	if minutes, err := strconv.ParseInt(input, 10, 64); err == nil {
		// number without unit: use minutes to ensure back compatibility
		if minutes > maxMinutes || minutes < -maxMinutes {
			return fmt.Errorf("invalid duration '%s': number of minutes is out of range", input)
		}

		*c = Duration(time.Duration(minutes) * time.Minute)

		loadLogger().Warn(fmt.Sprintf("Setting a duration without a unit is deprecated. Please use '%s min' instead.", input))

		return nil
	}

	duration, err := time.ParseDuration(input)
	if err == nil {
		*c = Duration(duration)

		return nil
	}

	return fmt.Errorf("invalid duration '%s': %w", input, err)
}
