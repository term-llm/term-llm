package usagetap

import "strconv"

// copilotCharge tracks the last attested cumulative total, independent of the
// token counters. An invalid replacement is not a reason to trust an earlier total.
type copilotCharge struct {
	nanoAIU               int64
	present, bad, sawDone bool
}

func (c *copilotCharge) observe(data []byte, o object, protocol Protocol) {
	if c.sawDone {
		c.bad = true
	}
	if c.bad || o["copilot_usage"] == nil || (protocol == Responses && !terminalResponseType(textValue(o["type"]))) {
		return
	}
	usage, unique := uniqueJSONField(data, "copilot_usage")
	if !unique {
		c.present = false
		return
	}
	total, unique := uniqueJSONField(usage, "total_nano_aiu")
	if !unique {
		c.present = false
		return
	}
	if total != nil {
		n, err := strconv.ParseUint(string(total), 10, 63)
		c.nanoAIU, c.present = int64(n), err == nil
	}
}
