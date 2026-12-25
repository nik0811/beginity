package seed

// Cities already offered in beginity-app/lib/options.ts, plus Moscow and
// Saint Petersburg for Russia. Labels match the product location strings.

var indiaCities = []string{
	"Ahmedabad, India", "Bengaluru, India", "Bhopal, India", "Bhubaneswar, India", "Chandigarh, India",
	"Chennai, India", "Coimbatore, India", "Delhi, India", "Goa, India", "Gurugram, India", "Guwahati, India",
	"Hyderabad, India", "Indore, India", "Jaipur, India", "Kochi, India", "Kolkata, India", "Lucknow, India",
	"Mumbai, India", "Nagpur, India", "Nashik, India", "Noida, India", "Patna, India", "Pune, India",
	"Surat, India", "Thiruvananthapuram, India", "Vadodara, India", "Visakhapatnam, India",
}

var usCities = []string{
	"Atlanta, Georgia, United States", "Austin, Texas, United States", "Boston, Massachusetts, United States",
	"Chicago, United States", "Denver, Colorado, United States", "Los Angeles, United States",
	"Miami, Florida, United States", "New York City, United States", "San Francisco, United States",
	"Seattle, United States", "Washington, District of Columbia, United States",
}

var europeCities = []string{
	"Amsterdam, The Netherlands", "Athens, Greece", "Barcelona, Spain", "Berlin, Germany", "Brussels, Belgium",
	"Bucharest, Romania", "Budapest, Hungary", "Cambridge, United Kingdom", "Copenhagen, Denmark",
	"Dublin, Ireland", "Edinburgh, United Kingdom", "Geneva, Switzerland", "Hamburg, Germany",
	"Helsinki, Finland", "Lisbon, Portugal", "London, United Kingdom", "Madrid, Spain",
	"Manchester, United Kingdom", "Milan, Italy", "Munich, Germany", "Oslo, Norway", "Paris, France",
	"Prague, Czechia", "Rome, Italy", "Stockholm, Sweden", "Tallinn, Estonia", "Vienna, Austria",
	"Warsaw, Poland", "Zürich, Switzerland",
}

var uaeCities = []string{
	"Abu Dhabi, United Arab Emirates", "Dubai, United Arab Emirates", "Sharjah, United Arab Emirates",
}

var russiaCities = []string{
	"Moscow, Russia", "Saint Petersburg, Russia",
}

type regionSpec struct {
	Name   string
	Share  int // out of 100
	Cities []string
}

var regions = []regionSpec{
	{Name: "India", Share: 40, Cities: indiaCities},
	{Name: "United States", Share: 25, Cities: usCities},
	{Name: "Europe", Share: 20, Cities: europeCities},
	{Name: "UAE", Share: 10, Cities: uaeCities},
	{Name: "Russia", Share: 5, Cities: russiaCities},
}

func regionForIndex(i, n int) regionSpec {
	// Exact shares for the default 100,000; for other counts, keep the same mix.
	if n <= 0 {
		n = DefaultCount
	}
	cuts := make([]int, len(regions))
	assigned := 0
	for r := 0; r < len(regions)-1; r++ {
		cuts[r] = n * regions[r].Share / 100
		assigned += cuts[r]
	}
	cuts[len(regions)-1] = n - assigned
	acc := 0
	for r, c := range cuts {
		acc += c
		if i < acc {
			return regions[r]
		}
	}
	return regions[len(regions)-1]
}
