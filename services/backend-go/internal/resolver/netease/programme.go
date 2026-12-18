package netease

// programme.go — Music163 programme/podcast (TODO1 group D):
// NetEase DJ radio search (cloudsearch type=1009) + programme
// listing for a radio (/api/dj/program/byradio).

import (
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// Programme is one DJ radio programme (podcast episode).
type Programme struct {
	ID          int64  `json:"id"`
	Name        string `json:"name"`
	RadioName   string `json:"radio_name"`
	DurationSec int    `json:"duration_sec"`
	URL         string `json:"url"`
}

// DJRadio is one DJ radio (podcast channel) search hit.
type DJRadio struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
	DJ   string `json:"dj"`
}

// SearchDJRadio searches DJ radios/podcast channels.
func (c *Client) SearchDJRadio(query string, limit int) ([]DJRadio, error) {
	if limit <= 0 || limit > 30 {
		limit = 10
	}
	form := url.Values{}
	form.Set("s", query)
	form.Set("type", "1009")
	form.Set("limit", strconv.Itoa(limit))
	form.Set("offset", "0")
	req, err := http.NewRequest(http.MethodPost, c.base+"/api/cloudsearch/pc",
		strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	body, err := c.do(req)
	if err != nil {
		return nil, err
	}
	var res struct {
		Code   int `json:"code"`
		Result struct {
			DjRadios []struct {
				ID   int64  `json:"id"`
				Name string `json:"name"`
				DJ   struct {
					Nickname string `json:"nickname"`
				} `json:"dj"`
			} `json:"djRadios"`
		} `json:"result"`
	}
	if err := decodeFirst(body, &res); err != nil {
		return nil, fmt.Errorf("netease djradio search: bad JSON: %w", err)
	}
	if res.Code != 200 {
		return nil, fmt.Errorf("netease djradio search: API code %d", res.Code)
	}
	out := make([]DJRadio, 0, len(res.Result.DjRadios))
	for _, r := range res.Result.DjRadios {
		out = append(out, DJRadio{ID: r.ID, Name: r.Name, DJ: r.DJ.Nickname})
	}
	return out, nil
}

// Programmes lists recent programmes of one DJ radio.
func (c *Client) Programmes(radioID int64, limit int) ([]Programme, error) {
	if limit <= 0 || limit > 30 {
		limit = 10
	}
	u := c.base + "/api/dj/program/byradio?radioId=" +
		strconv.FormatInt(radioID, 10) + "&limit=" + strconv.Itoa(limit) +
		"&offset=0"
	req, err := http.NewRequest(http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	body, err := c.do(req)
	if err != nil {
		return nil, err
	}
	var res struct {
		Code     int `json:"code"`
		Programs []struct {
			ID       int64  `json:"id"`
			Name     string `json:"name"`
			Duration int64  `json:"duration"`
			Radio    struct {
				Name string `json:"name"`
			} `json:"radio"`
			MainTrackID int64 `json:"mainTrackId"`
		} `json:"programs"`
	}
	if err := decodeFirst(body, &res); err != nil {
		return nil, fmt.Errorf("netease programmes: bad JSON: %w", err)
	}
	if res.Code != 200 {
		return nil, fmt.Errorf("netease programmes: API code %d", res.Code)
	}
	out := make([]Programme, 0, len(res.Programs))
	for _, p := range res.Programs {
		out = append(out, Programme{
			ID: p.ID, Name: p.Name, RadioName: p.Radio.Name,
			DurationSec: int(p.Duration / 1000),
			URL: "https://music.163.com/program?id=" +
				strconv.FormatInt(p.ID, 10),
		})
	}
	return out, nil
}
