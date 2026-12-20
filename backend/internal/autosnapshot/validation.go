package autosnapshot

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/go-playground/validator/v10"

	"github.com/dbulashev/dasha/internal/pkg/cronsched"
)

var validate = validator.New()

func (c Config) Validate() error {
	if err := validate.Struct(c); err != nil {
		return fmt.Errorf("invalid config | %w", err)
	}

	// The daemon falls back to a daily run on an unparsable schedule, so a bad
	// expression would otherwise be accepted and quietly ignored.
	if _, err := cronsched.Parse(c.HotSchedule); err != nil {
		return fmt.Errorf("invalid config | hot_schedule: %w", err)
	}

	if _, err := cronsched.Parse(c.IOSchedule); err != nil {
		return fmt.Errorf("invalid config | io_schedule: %w", err)
	}

	return validateSpikeCross(c.Defaults.ActivitySpike)
}

// Validates the effective result (override merged onto the current defaults).
func (c Config) ValidateOverride(raw map[string]any) error {
	if len(raw) == 0 {
		return nil // empty override deletes the row
	}

	in, err := parseOverrideStrict(raw)
	if err != nil {
		return err
	}

	merged := c.Defaults
	in.applyTo(&merged)

	return validateMergedDefaults(merged)
}

// Merges leniently, the raw was validated when written. For changed defaults, so a
// tighter default cannot silently invalidate a stored override.
func (c Config) ValidateEffective(raw map[string]any) error {
	return validateMergedDefaults(c.EffectiveFor(raw))
}

func validateMergedDefaults(td TriggerDefaults) error {
	if err := validate.Struct(td); err != nil {
		return fmt.Errorf("invalid override | %w", err)
	}

	return validateSpikeCross(td.ActivitySpike)
}

// The baseline is a moving average over window_size: a spike lasting comparably long
// inflates its own baseline and never fires. Twice the duration keeps most of the
// baseline made of pre-spike samples.
func validateSpikeCross(s ActivitySpikeTrigger) error {
	if 2*s.SpikeDuration > s.WindowSize {
		return errors.New("spike_duration must be <= window_size / 2")
	}

	return nil
}

func parseOverrideStrict(raw map[string]any) (OverrideInput, error) {
	var in OverrideInput

	if err := rejectNullFields(raw, ""); err != nil {
		return in, err
	}

	b, err := json.Marshal(raw)
	if err != nil {
		return in, fmt.Errorf("marshal override | %w", err)
	}

	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()

	if err := dec.Decode(&in); err != nil {
		return in, fmt.Errorf("decode override | %w", err)
	}

	return in, nil
}

// A null decodes into a nil pointer like an absent field, so it would be stored as a silent no-op.
func rejectNullFields(v any, path string) error {
	switch t := v.(type) {
	case nil:
		if path == "" {
			path = "override"
		}

		return fmt.Errorf("override field %q must not be null", path)
	case map[string]any:
		for k, child := range t {
			name := k
			if path != "" {
				name = path + "." + k
			}

			if err := rejectNullFields(child, name); err != nil {
				return err
			}
		}
	}

	return nil
}
