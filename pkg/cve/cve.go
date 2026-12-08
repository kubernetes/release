/*
Copyright 2021 The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package cve

import (
	"errors"
	"fmt"
	"math"
	"regexp"
	"strings"

	cvss "github.com/goark/go-cvss/v3/metric"
)

// CVE Information of a linked CVE vulnerability.
type CVE struct {
	ID            string  `json:"id"                 yaml:"id"`                 // CVE ID, eg CVE-2019-1010260
	Title         string  `json:"title"              yaml:"title"`              // Title of the vulnerability
	Description   string  `json:"description"        yaml:"description"`        // Description text of the vulnerability
	TrackingIssue string  `json:"issue"              yaml:"issue"`              // Link to the vulnerability tracking issue (url, optional)
	CVSSVector    string  `json:"vector"             yaml:"vector"`             // Full CVSS vector string, CVSS:3.1/AV:N/AC:H/PR:H/UI:R/S:U/C:H/I:H/A:H
	CVSSScore     float32 `json:"score"              yaml:"score"`              // Numeric CVSS score (eg 6.2)
	CVSSRating    string  `json:"rating"             yaml:"rating"`             // Severity bucket (eg Medium)
	CalcLink      string  `json:"calclink,omitempty" yaml:"calclink,omitempty"` // Link to the CVE calculator (automatic)
	LinkedPRs     []int   `json:"linkedPRs"          yaml:"linkedPRs"`          // List of linked PRs (to remove them from the release notes doc)
}

// ReadRawInterface populates the CVE data struct from the raw array
// as returned by the YAML parser.
func (cve *CVE) ReadRawInterface(cvedata any) error {
	fields, err := normalizeCVEMap(cvedata)
	if err != nil {
		return err
	}

	if val, ok := fields["id"].(string); ok {
		cve.ID = val
	}

	if val, ok := fields["title"].(string); ok {
		cve.Title = val
	}

	// The tracking issue is stored as `issue` but the field name is also
	// accepted to support maps written from the marshalled struct.
	if val, ok := fields["issue"].(string); ok {
		cve.TrackingIssue = val
	} else if val, ok := fields["trackingissue"].(string); ok {
		cve.TrackingIssue = val
	}

	if val, ok := fields["vector"].(string); ok {
		cve.CVSSVector = val
	}

	if val, ok := toFloat(fields["score"]); ok {
		cve.CVSSScore = float32(val)
	}

	if val, ok := fields["rating"].(string); ok {
		cve.CVSSRating = val
	}

	if val, ok := fields["description"].(string); ok {
		cve.Description = val
	}
	// Linked PRs is a list of the PR IDs
	// `pullrequests` was the key written by older versions of the map template.
	val, ok := fields["linkedprs"].([]any)
	if !ok {
		val, ok = fields["pullrequests"].([]any)
	}

	if ok {
		cve.LinkedPRs = []int{}

		for _, prid := range val {
			if prid, ok := toInt(prid); ok {
				cve.LinkedPRs = append(cve.LinkedPRs, prid)
			}
		}
	}

	return nil
}

// normalizeCVEMap converts the raw CVE data map as returned by the YAML
// parser to a map keyed by lowercased strings. Both map[string]any (yaml.v3
// and later) and map[any]any (yaml.v2) are supported.
func normalizeCVEMap(cvedata any) (map[string]any, error) {
	fields := map[string]any{}

	switch rawFields := cvedata.(type) {
	case map[string]any:
		for key, value := range rawFields {
			fields[strings.ToLower(key)] = value
		}
	case map[any]any:
		for key, value := range rawFields {
			keyString, ok := key.(string)
			if !ok {
				continue
			}

			fields[strings.ToLower(keyString)] = value
		}
	default:
		return nil, fmt.Errorf("unable to read CVE data, unexpected type %T", cvedata)
	}

	return fields, nil
}

// toFloat converts the numeric types the YAML parser can return to a float64.
func toFloat(value any) (float64, bool) {
	switch num := value.(type) {
	case float64:
		return num, true
	case float32:
		return float64(num), true
	case int:
		return float64(num), true
	case int64:
		return float64(num), true
	case uint64:
		return float64(num), true
	default:
		return 0, false
	}
}

// toInt converts the numeric types the YAML parser can return to an int.
func toInt(value any) (int, bool) {
	switch num := value.(type) {
	case int:
		return num, true
	case int64:
		return int(num), true
	case uint64:
		if num > math.MaxInt {
			return 0, false
		}

		return int(num), true
	case float64:
		return int(num), true
	default:
		return 0, false
	}
}

// Validate checks the data defined in a CVE map is complete and valid.
func (cve *CVE) Validate() (err error) {
	// Verify that rating is defined and a known string
	if cve.CVSSRating == "" {
		return errors.New("missing CVSS rating from CVE data")
	}

	// Check rating is a valid string
	if _, ok := map[string]bool{
		"None": true, "Low": true, "Medium": true, "High": true, "Critical": true,
	}[cve.CVSSRating]; !ok {
		return errors.New("invalid CVSS rating")
	}

	// Check vector string is not empty
	if cve.CVSSVector == "" {
		return errors.New("string CVSS vector missing from CVE data")
	}

	var bm cvss.Metrics
	// Parse the vector string to make sure it is well formed
	if len(cve.CVSSVector) == 44 {
		bm, err = cvss.NewBase().Decode(cve.CVSSVector)
	} else {
		bm, err = cvss.NewTemporal().Decode(cve.CVSSVector)
	}

	if err != nil {
		return fmt.Errorf("parsing CVSS vector string: %w", err)
	}

	cve.CalcLink = fmt.Sprintf(
		"https://www.first.org/cvss/calculator/%s#%s", bm.BaseMetrics().Ver.String(), cve.CVSSVector,
	)

	if cve.CVSSScore == 0 {
		return errors.New("missing CVSS score from CVE data")
	}

	if cve.CVSSScore < 0 || cve.CVSSScore > 10 {
		return errors.New("out of range CVSS score, should be 0.0 - 10.0")
	}

	if err := ValidateID(cve.ID); err != nil {
		return fmt.Errorf("checking CVE ID: %w", err)
	}

	// Title and description must not be empty
	if cve.Title == "" {
		return errors.New("title missing from CVE data")
	}

	if cve.Description == "" {
		return errors.New("missing CVE description from CVE data")
	}

	return nil
}

// ValidateID checks if a CVE IS string is valid.
func ValidateID(cveID string) error {
	if cveID == "" {
		return errors.New("empty CVE ID string")
	}

	// Verify that the CVE ID is well formed
	if !regexp.MustCompile(CVEIDRegExp).MatchString(cveID) {
		return errors.New("not well formed CVS ID")
	}

	return nil
}
