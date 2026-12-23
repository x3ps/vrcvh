package library

import "encoding/json"

func (v Video) MarshalJSON() ([]byte, error) {
	type fields Video
	return json.Marshal(struct {
		fields
		Private bool `json:"private"`
	}{fields(v), v.Scope != "public"})
}
