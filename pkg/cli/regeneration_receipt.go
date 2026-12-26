package cli

import "encoding/json"

// The server commits a replacement only once. A replay confirms the
// operation while withholding the new credential.
func regenerationReceipt(p *Printer, response []byte) (bool, error) {
	var receipt struct {
		Done  bool   `json:"done"`
		ActID string `json:"act_id"`
	}
	if json.Unmarshal(response, &receipt) != nil || !receipt.Done {
		return false, nil
	}
	if p.Format == OutputJSON {
		PrintRemoteJSON(p, response)
		return true, nil
	}
	return true, (remotePATMint{Done: true, ActID: receipt.ActID}).deliveryError()
}
