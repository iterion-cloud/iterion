package gitgateway

import (
	"bytes"
	"strings"
)

// reasonPrefix opens every refusal reason the client sees, so a refused
// push names the gateway, not the forge, in git's ` ! [remote rejected]`.
const reasonPrefix = "iterion gateway: "

// siblingRefused is the reason given to a command the policy let through,
// when another command of the same push was refused: one refusal refuses the
// request, nothing of it reaches the forge.
const siblingRefused = "another command of this push was refused"

// sideBandChunk is the payload a side-band packet carries at most beside its
// band byte, under the side-band-64k limit and the side-band one alike.
const sideBandChunk = 999

// refusalReport renders the receive-pack result that refuses every command of
// req: `unpack ok`, then one `ng <ref> iterion gateway: <reason>` per command
// in the order the client sent them, then a flush. reasons[i] is command i's
// own reason; an empty one becomes siblingRefused. When the client asked for
// side-band, the report travels on band 1 and the response ends with a flush
// of its own, as receive-pack writes it.
func refusalReport(req *pushRequest, reasons []string) ([]byte, error) {
	var report bytes.Buffer
	lines := []string{"unpack ok\n"}
	for i, c := range req.commands {
		reason := siblingRefused
		if i < len(reasons) && reasons[i] != "" {
			reason = reasons[i]
		}
		lines = append(lines, "ng "+c.Ref+" "+reasonPrefix+oneLine(reason)+"\n")
	}
	for _, l := range lines {
		pkt, err := encodePkt([]byte(l))
		if err != nil {
			return nil, err
		}
		report.Write(pkt)
	}
	report.WriteString(pktFlush)
	if !req.sideBand() {
		return report.Bytes(), nil
	}
	var out bytes.Buffer
	data := report.Bytes()
	for len(data) > 0 {
		n := min(len(data), sideBandChunk)
		pkt, err := encodePkt(append([]byte{1}, data[:n]...))
		if err != nil {
			return nil, err
		}
		out.Write(pkt)
		data = data[n:]
	}
	out.WriteString(pktFlush)
	return out.Bytes(), nil
}

// oneLine keeps a reason on the one line a status report gives it.
func oneLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}
