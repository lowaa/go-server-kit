package deidentify

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestLabelDetector(t *testing.T) {
	cases := []struct {
		name string
		text string
		want []string
	}{
		{"patient", "Patient: CITIZEN, Jane", []string{"PERSON: CITIZEN, Jane"}},
		{"colon lost at line start", "Patient SMITH John\nFull Blood Count", []string{"PERSON: SMITH John"}},
		{"odd spacing around colon", "Patient :SMITH", []string{"PERSON: SMITH"}},
		{"columns", "Name: Jane Citizen    DOB: 03/07/1984    Sex: F", []string{"PERSON: Jane Citizen", "DOB: 03/07/1984"}},
		{"value stops at the next field", "Patient: SMITH, Jane Sex: F", []string{"PERSON: SMITH, Jane"}},
		{"value stops at the next label", "Patient: SMITH, Jane DOB: 03/07/1984", []string{"PERSON: SMITH, Jane", "DOB: 03/07/1984"}},
		{"dob takes only the date", "DOB: 03/07/1984 Sex F", []string{"DOB: 03/07/1984"}},
		{"dob with OCR spacing", "D.O.B 1 2/1 1/1971   Sex M", []string{"DOB: 1 2/1 1/1971"}},
		{"date of birth in words", "Date of Birth: 3 July 1984", []string{"DOB: 3 July 1984"}},
		{"dob after a colon even if garbled", "DOB: O3/O7/l984", []string{"DOB: O3/O7/l984"}},
		{"value on the next line", "Patient Name\nSMITH, John Q\nFull Blood Count", []string{"PERSON: SMITH, John Q"}},
		{"misread patient label", "Patlent Name\nVANTWEST , Theodora M\nLIPID STUDIES", []string{"PERSON: VANTWEST , Theodora M"}},
		{"misread patient label with a colon", "Pat1ent: CITIZEN, Jane", []string{"PERSON: CITIZEN, Jane"}},
		{"misread patient id", "Patiemt ID 12345", []string{"MRN: 12345"}},
		{"any misread word before name alone on its line", "Pateint Name\nCITIZEN, Jane\nFull Blood Count", []string{"PERSON: CITIZEN, Jane"}},
		{"misread word before name, value on the line", "Pateint Name CITIZEN, Jane", []string{}},
		{"label then a blank line", "Patient Name\n\nFull Blood Count", []string{}},
		{"address", "Address: 42 Example Street, Faketown NSW 2999", []string{"ADDRESS: 42 Example Street, Faketown NSW 2999"}},
		{"address wrapped after a comma", "Address: 42 Example Street,\n   Faketown NSW 2999\nDOB: 03/07/1984", []string{"ADDRESS: 42 Example Street,\n   Faketown NSW 2999", "DOB: 03/07/1984"}},
		{"address ends at its line without a comma", "Address: 42 Example Street\nFull Blood Count", []string{"ADDRESS: 42 Example Street"}},
		{"wrapped address stops at the next label", "Address: 42 Example Street,\nDOB: 03/07/1984", []string{"ADDRESS: 42 Example Street", "DOB: 03/07/1984"}},
		{"referring doctor", "Ref Dr: Dr A. Specimen", []string{"PERSON: Dr A. Specimen"}},
		{"requesting doctor", "Requesting Doctor: Dr B. Placeholder", []string{"PERSON: Dr B. Placeholder"}},
		{"patient id is a record number", "Patient ID 12345", []string{"MRN: 12345"}},
		{"ur", "UR: 0098812", []string{"MRN: 0098812"}},
		{"mrn", "MRN  A1234567", []string{"MRN: A1234567"}},
		{"medicare", "Medicare No: 2123 45670 1", []string{"MEDICARE: 2123 45670 1"}},
		{"ihi", "IHI No. 8003 6000 0000 0007", []string{"IHI: 8003 6000 0000 0007"}},
		{"lab number without colon", "Lab No 26-4471923     Collected: 14/08/2026", []string{"LAB_NUMBER: 26-4471923"}},
		{"accession", "Accession No. 77-120044", []string{"LAB_NUMBER: 77-120044"}},
		{"crlf", "Patient: SMITH\r\nDOB: 03/07/1984\r\n", []string{"PERSON: SMITH", "DOB: 03/07/1984"}},

		{"lab name stays", "Acme Pathology Lab\nLaboratory: Acme Pathology", []string{}},
		{"label words in prose stay", "the name of the test was HbA1c, my patient portal", []string{}},
		{"name of the test alone on its line", "the name of the test\nHbA1c 5.4 %", []string{}},
		{"prose ending in name", "I changed my name\nlast year", []string{}},
		{"test name heading", "Test Name\nHaemoglobin 151 g/L", []string{}},
		{"lab name heading", "Lab Name\nAcme Pathology", []string{}},
		{"clinic name heading", "Clinic Name\nFaketown Medical", []string{}},
		{"label inside a word", "Filename: report.pdf\nRenamed: yes", []string{}},
		{"given names", "Given Names: Jane Maree", []string{"PERSON: Jane Maree"}},
		{"line-start prose with no number", "Episode of dizziness on 2 September", []string{}},
		{"line-start prose that isn't a date", "Do B vitamins help?", []string{}},
		{"collected date stays", "Collected: 14/08/2026 08:15     Reported: 15/08/2026", []string{}},
	}
	d := NewLabelDetector()
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			assert.Equal(t, c.want, found(t, d, c.text))
		})
	}
}
