package api

// The Gmail setup ends with a real test mail. The stand-in Google server of these tests delivers no mail, so
// the step is off here. It is verified against real Gmail (docs/STATUS.md).
func init() { gmailSetupSelfTest = false }
