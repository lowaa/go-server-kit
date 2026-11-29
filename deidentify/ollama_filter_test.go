package deidentify

import (
	"bytes"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/assert"
)

// The strings in these tests are ones gemma3:1b answered with when
// benchmark runs asked it about synthetic fixtures.

func TestOllama_TimesNumbersAndUnitsAreNotIdentifiers(t *testing.T) {
	text := "Took amoxicillin from 10 to 18 April 2025, 500mg twice a day. Fell at 7:45 this morning; " +
		"ran 5k on Sunday; better by last night, and in autumn; seen on the 9th, 1 May and 3 Mar 2026."
	var ids []OllamaIdentifier
	for _, v := range []string{
		"10 to 18 April 2025", "500mg twice a day", "twice a day", "7:45 this morning", "this", "morning",
		"5k", "Sunday", "on Sunday", "last night", "autumn", "the 9th", "1 May", "3 Mar 2026",
	} {
		ids = append(ids, OllamaIdentifier{Text: v, Type: Person}, OllamaIdentifier{Text: v, Type: Place})
	}
	f := newFakeOllama(t, answering(ids...))
	s := ollamaSession(t, newOllamaT(t, f, nil))
	assert.Equal(t, text, strip(t, s, text))
}

func TestOllama_AResultRowsLabelIsNotAnIdentifier(t *testing.T) {
	report := "FULL BLOOD COUNT\n" +
		"Haemoglobin         128      g/L        (115-165)\n" +
		"Iron                 9      umol/L    L   (10-30)\n" +
		"TSH\t4.9\tmIU/L\t(0.4-4.0)\tH\n" +
		"HbA1c (IFCC)\t43\tmmol/mol\t(<42)\tH\n" +
		"Transferrin Sat      12     %         L   (15-45)\n"
	f := newFakeOllama(t, answering(
		OllamaIdentifier{Text: "Haemoglobin", Type: Person},
		OllamaIdentifier{Text: "128 g/L", Type: Person},
		OllamaIdentifier{Text: "(115-165)", Type: Person},
		OllamaIdentifier{Text: "Iron", Type: Person},
		OllamaIdentifier{Text: "TSH", Type: Person},
		OllamaIdentifier{Text: "mIU/L", Type: Person},
		OllamaIdentifier{Text: "HbA1c", Type: Person},
		OllamaIdentifier{Text: "Transferrin Sat", Type: Organisation},
	))
	s := ollamaSession(t, newOllamaT(t, f, nil))
	assert.Equal(t, report, strip(t, s, report))
}

func TestOllama_LowerCaseOrganisationsPlacesAndAddressesAreNotIdentifiers(t *testing.T) {
	text := "I had shingles; my blood sugar is up, so metformin. Iron deficiency pattern."
	f := newFakeOllama(t, answering(
		OllamaIdentifier{Text: "shingles", Type: Organisation},
		OllamaIdentifier{Text: "blood sugar", Type: Place},
		OllamaIdentifier{Text: "metformin", Type: Address},
		OllamaIdentifier{Text: "Iron deficiency pattern", Type: Place},
	))
	s := ollamaSession(t, newOllamaT(t, f, nil))
	assert.Equal(t, text, strip(t, s, text))
}

// Only a result row's label is left: a name the text also puts at the start
// of a line that looks like a result is hidden everywhere else.
func TestOllama_AResultRowSparesOnlyItsLabel(t *testing.T) {
	f := newFakeOllama(t, answering(OllamaIdentifier{Text: "Quillfeather", Type: Person}))
	s := ollamaSession(t, newOllamaT(t, f, nil))
	assert.Equal(t,
		"Seen with [PERSON_1] today.\nQuillfeather 123 mg/L (1-2)\nIRON STUDIES for [PERSON_1]",
		strip(t, s, "Seen with Quillfeather today.\nQuillfeather 123 mg/L (1-2)\nIRON STUDIES for QUILLFEATHER"))
}

// An organisation written as a name anywhere is hidden everywhere it is.
func TestOllama_AProperNameAnywhereIsHiddenEverywhere(t *testing.T) {
	f := newFakeOllama(t, answering(OllamaIdentifier{Text: "Tumbleweed Flat", Type: Place}))
	s := ollamaSession(t, newOllamaT(t, f, nil))
	assert.Equal(t, "moved to [PLACE_1]; [PLACE_1] is quiet.", strip(t, s, "moved to tumbleweed flat; Tumbleweed Flat is quiet."))
}

func TestOllama_RejectionsAreCountedByReason(t *testing.T) {
	f := newFakeOllama(t, answering(
		OllamaIdentifier{Text: "last night", Type: Person},
		OllamaIdentifier{Text: "1 May", Type: Place},
		OllamaIdentifier{Text: "shingles", Type: Organisation},
		OllamaIdentifier{Text: "TSH", Type: Person},
		OllamaIdentifier{Text: "Ferritin", Type: Person},
		OllamaIdentifier{Text: "today", Type: Place},
		OllamaIdentifier{Text: "Wombatvale Clinic", Type: Organisation},
	))
	var logs bytes.Buffer
	d := newOllamaT(t, f, &OllamaOptions{LogHandler: slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})})
	s := ollamaSession(t, d)
	strip(t, s, "Had shingles at Wombatvale Clinic last night; better today and by 1 May.\nTSH 4.9 mIU/L (0.4-4.0)\nFerritin 18 ug/L (30-500)")
	for _, want := range []string{"found=1 ", "dropped=0 ", "rejected_no_name_word=3 ", "rejected_not_proper_name=1 ", "rejected_result_row=2 "} {
		assert.Contains(t, logs.String(), want)
	}
	for _, v := range []string{"shingles", "Wombatvale", "TSH"} {
		assert.NotContains(t, logs.String(), v, "logs hold counts, never text")
	}
}

// The other side of the rules: what they let through is what the layer is
// for.
func TestOllama_NamesStillFound(t *testing.T) {
	text := "Saw Dr Specimen-Reyes at Sampleton Medical Centre on Monday. jonah drove me to " +
		"KOALAVILLE DISTRICT HOSPITAL in Tumbleweed Flat; she lives at 14 example close. " +
		"Specimen from June Marchetti-Quill, referred by her GP at St Placeholder's.\n" +
		"QUILLFEATHER, JONAH                 M   41Y\n" +
		"Seen by Hamish Testperson 0000000A (02) 5550 1234\n"
	f := newFakeOllama(t, answering(
		OllamaIdentifier{Text: "Specimen-Reyes", Type: Person},
		OllamaIdentifier{Text: "Sampleton Medical Centre", Type: Organisation},
		OllamaIdentifier{Text: "jonah", Type: Person},
		OllamaIdentifier{Text: "KOALAVILLE DISTRICT HOSPITAL", Type: Organisation},
		OllamaIdentifier{Text: "Tumbleweed Flat", Type: Place},
		OllamaIdentifier{Text: "14 example close", Type: Address},
		OllamaIdentifier{Text: "June Marchetti-Quill", Type: Person},
		OllamaIdentifier{Text: "St Placeholder's", Type: Organisation},
		OllamaIdentifier{Text: "QUILLFEATHER", Type: Person},
		OllamaIdentifier{Text: "Hamish Testperson", Type: Person},
	))
	s := ollamaSession(t, newOllamaT(t, f, nil))
	assert.Equal(t,
		"Saw Dr [PERSON_1] at [ORGANISATION_1] on Monday. [PERSON_2] drove me to "+
			"[ORGANISATION_2] in [PLACE_1]; she lives at [ADDRESS_1]. "+
			"Specimen from [PERSON_3], referred by her GP at [ORGANISATION_3].\n"+
			"[PERSON_4], [PERSON_2]                 M   41Y\n"+
			"Seen by [PERSON_5] 0000000A [PHONE_1]\n",
		strip(t, s, text))
}

func TestProperName(t *testing.T) {
	for _, c := range []struct {
		typ   EntityType
		value string
		want  bool
	}{
		{Organisation, "St Placeholder's Hospital", true},
		{Organisation, "EXAMPLE PATHOLOGY", true},
		{Organisation, "van der Berg Clinic", true},
		{Place, "Clinique de la Paix", true},
		{Organisation, "Wombatvale clinic", false},
		{Place, "blood sugar", false},
		{Address, "14 example close", true},
		{Address, "4/9 sample parade", true},
		{Address, "2.5mg ramipril", false},
		{Address, "the 9th", false},
	} {
		assert.Equal(t, c.want, properName(c.typ, c.value), c.value)
	}
}

// A string rejected under one type is still judged under another.
func TestOllama_RejectedUnderOneTypeFoundUnderAnother(t *testing.T) {
	f := newFakeOllama(t, answering(
		OllamaIdentifier{Text: "jonah", Type: Place},
		OllamaIdentifier{Text: "jonah", Type: Person},
	))
	s := ollamaSession(t, newOllamaT(t, f, nil))
	assert.Equal(t, "[PERSON_1] came too", strip(t, s, "jonah came too"))
}

func TestHasNameWord(t *testing.T) {
	for _, c := range []struct {
		value string
		want  bool
	}{
		{"10 to 18 April 2025", false},
		{"(<6.0)", false},
		{"x10^9/L", false},
		{"Jan", true},
		{"3 Jan", false},
		{"Sat 4 May", false},
		{"Jan Kowalski", true},
		{"P. FAKENAME-HOLT", true},
		{"J. S.", false},
		{"O'Brien", true},
		{"half marathon", true},
		{"Dr", false},
		{"Dr Lee", true},
	} {
		assert.Equal(t, c.want, hasNameWord(c.value), c.value)
	}
}

func TestLabelsResultRow(t *testing.T) {
	for _, c := range []struct {
		line, value string
		want        bool
	}{
		{"Haemoglobin 128 g/L (115-165)", "Haemoglobin", true},
		{"eGFR          58    mL/min/1.73m2  L (>59)", "eGFR", true},
		{"Cholesterol       5.9 mmol/L   H  (<5.5)", "Cholesterol", true},
		{"MCV                 88       fL", "MCV", true},
		{"Neutrophils 4.1", "Neutrophils", false},
		{"QUILLFEATHER, JONAH                 M   41Y", "JONAH", false},
		{"Ph (02) 5550 1234", "Ph", false},
		{"Address: 14 Example Close, Tumbleweed Flat NSW 2999", "Example", false},
		{"Collected: 23/05/2026 08:15       Received: 23/05/2026 11:02", "Received", false},
		// A name on a result's line, after its label, is not the label.
		{"Iron 9 umol/L (10-30) checked by Bartholomew Wombat", "Bartholomew", false},
	} {
		text := "HEADER\n" + c.line + "\nFOOTER"
		start := len("HEADER\n") + indexOf(c.line, c.value)
		o := &occurrence{text: text, start: start, end: start + len(c.value)}
		assert.Equal(t, c.want, labelsResultRow(o), c.line)
	}
}

func indexOf(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	panic(sub + " not in " + s)
}
