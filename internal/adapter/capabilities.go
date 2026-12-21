package adapter

import (
	"encoding/xml"
)

func (a *App) capabilities() ([]byte, error) {
	type search struct {
		Available string `xml:"available,attr"`
		Params    string `xml:"supportedParams,attr"`
		Engine    string `xml:"searchEngine,attr,omitempty"`
	}
	type capCategory struct {
		ID   int           `xml:"id,attr"`
		Name string        `xml:"name,attr"`
		Sub  []capCategory `xml:"subcat"`
	}
	v := struct {
		XMLName xml.Name `xml:"caps"`
		Server  struct {
			Title string `xml:"title,attr"`
		} `xml:"server"`
		Limits struct {
			Max     int `xml:"max,attr"`
			Default int `xml:"default,attr"`
		} `xml:"limits"`
		Search     search        `xml:"searching>search"`
		TV         search        `xml:"searching>tv-search"`
		Movie      search        `xml:"searching>movie-search"`
		Categories []capCategory `xml:"categories>category"`
	}{Search: search{"yes", "q", "raw"}, TV: search{"yes", "q,season,ep", "raw"}, Movie: search{"yes", "q", "raw"}}
	v.Server.Title = "TwojLimitarr"
	v.Limits.Max, v.Limits.Default = 100, 100
	if a.Catalog != nil {
		v.TV.Params = "q,tvdbid,season,ep"
	}
	if a.radarr != nil {
		v.Movie.Params = "q,imdbid,tmdbid"
	}
	for _, c := range categories {
		cat := capCategory{ID: c.ID, Name: c.Name}
		if c.ID == 5000 {
			cat.Sub = []capCategory{{ID: 5040, Name: "HD"}}
		}
		v.Categories = append(v.Categories, cat)
	}
	b, err := xml.Marshal(v)
	return append([]byte(xml.Header), b...), err
}
