// SPDX-License-Identifier: Apache-2.0

package modelformat

// UnservableRows returns the provider type and model name of every unservables row, for the table
// test.
func UnservableRows() [][2]string {
	out := make([][2]string, len(unservables))
	for i, u := range unservables {
		out[i] = [2]string{u.Provider, u.Model}
	}
	return out
}

// PreferenceFormats returns the format of every preference row, for the table test.
func PreferenceFormats() []Format {
	out := make([]Format, len(preferences))
	for i, p := range preferences {
		out[i] = p.Format
	}
	return out
}
