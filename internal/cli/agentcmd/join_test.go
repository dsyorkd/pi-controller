package agentcmd

import "testing"

func TestCheckControllerURL(t *testing.T) {
	cases := []struct {
		url      string
		insecure bool
		wantErr  bool
	}{
		{"https://pi:8080", false, false},
		{"http://pi:8080", false, true},
		{"http://pi:8080", true, false},
		{"ftp://pi", true, true},
		{"pi:8080", false, true},
		{"", false, true},
	}
	for _, c := range cases {
		err := checkControllerURL(c.url, c.insecure)
		if (err != nil) != c.wantErr {
			t.Errorf("checkControllerURL(%q, %v) error = %v, wantErr %v", c.url, c.insecure, err, c.wantErr)
		}
	}
}
