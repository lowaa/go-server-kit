// Package deidentify replaces personal identifiers in text with typed
// tokens ([PERSON_1], [PHONE_1], [DOB_1]) before the text goes to a model,
// and restores them in the string values of the model's JSON answer.
//
// It removes identifiers -- who a person is -- not health data: results,
// medications, diagnoses and dates (other than a date of birth) pass
// through, because they are what the model is asked about. Stripped text
// is therefore not anonymous.
//
// A Redactor holds the detectors and is shared. Each request gets a
// Session, which keeps the value<->token map in memory: it is never logged
// or put in an error, and leaves only through Session.MarshalState.
package deidentify
