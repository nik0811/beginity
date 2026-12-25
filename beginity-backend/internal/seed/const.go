package seed

import "regexp"

const (
	DefaultCount     = 100_000
	DefaultBatchSize = 5_000
	DefaultRNGSeed   = 1
	RosterHeader     = "email,username,display_name,domain,region,batch"
	SeedEmailPrefix  = "seed."
	SeedEmailDomain  = "@beginity.invalid"
	FounderUsername  = "nikhil"
	LiveNamespace    = "founderverse"
	LiveContext      = "k3s"
	LiveSecret       = "founderverse-backend-env"
	PostgresService  = "founderverse-backend-postgres"
	SeaweedService   = "founderverse-backend-seaweedfs"
	ManifestRelPath  = "seed/images/manifest.json"
	RosterRelPath    = "seed/accounts.csv"
	AvatarWindow     = 48
	BannerWindow     = 32
	PostImageWindow  = 24
	LogoWindow       = 16
)

var (
	usernameRe = regexp.MustCompile(`^[a-z0-9_]{3,20}$`)
	slugRe     = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{1,38}[a-z0-9])$`)
	uuidRe     = regexp.MustCompile(`(?i)^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
)

var reservedUsernames = map[string]bool{
	"admin": true, "support": true, "beginity": true, "settings": true, "api": true,
	"help": true, "moderator": true, "system": true, "new": true, "edit": true,
	"nikhil": true, "seed_pool": true,
}

var memberTypes = []string{"Founder", "Aspiring Founder", "Investor", "Builder", "Creator", "Executive", "Other"}

var domains = []string{
	"AI", "SaaS", "Fintech", "Healthtech", "Edtech", "E-commerce", "Marketplaces",
	"Climate", "Developer tools", "Cybersecurity", "Robotics", "Deeptech",
}

var skills = []string{
	"Product management", "Software engineering", "Frontend", "Backend", "Mobile development",
	"AI and machine learning", "Data science", "DevOps", "Cloud", "Cybersecurity", "UX design", "UI design",
	"Branding", "Growth", "Marketing", "Content", "SEO", "Sales", "Business development", "Partnerships",
	"Fundraising", "Finance", "Accounting", "Legal", "Operations", "Strategy", "Hiring", "People and culture",
	"Customer success", "Community", "Public relations", "Supply chain", "Hardware", "Research", "No-code",
	"Go-to-market", "Pricing", "Analytics", "Leadership", "Project management",
}

var interests = []string{
	"AI", "SaaS", "Fintech", "Healthtech", "Edtech", "E-commerce", "Marketplaces", "Climate", "Energy", "Agritech",
	"Logistics", "Mobility", "Proptech", "Developer tools", "Cybersecurity", "Consumer apps", "Creator economy",
	"Gaming", "Media", "Travel", "Food", "Hardware", "Robotics", "Biotech", "Deeptech", "Space", "Web3",
	"Social impact", "Open source", "Bootstrapping", "Venture capital", "Angel investing", "Remote work", "Mentoring",
}

var industries = []string{
	"AI", "SaaS", "Fintech", "Healthtech", "Edtech", "E-commerce", "Marketplace", "Climate", "Energy", "Agritech",
	"Logistics", "Mobility", "Proptech", "Insurtech", "Legaltech", "HR tech", "Developer tools", "Cybersecurity",
	"Data and analytics", "Cloud infrastructure", "Consumer", "Social", "Media and entertainment", "Gaming",
	"Creator economy", "Travel and hospitality", "Food and beverage", "Retail", "Manufacturing", "Hardware",
	"Robotics", "IoT", "Biotech", "Deeptech", "Space", "Web3", "Govtech", "Nonprofit", "Professional services",
	"Real estate",
}

var topics = []string{
	"AI", "SaaS", "Fundraising", "Hiring", "Product", "Growth", "Marketing", "Sales", "Design", "Engineering",
	"Fintech", "Climate", "Health", "Education", "Bootstrapping", "Launch", "Lessons", "Remote", "Community",
	"Open source",
}

// Weighted toward AI, SaaS, Product, Engineering, Fundraising, Hiring, Launch.
var topicWeights = []int{
	18, 14, 10, 10, 12, 5, 3, 3, 2, 12,
	3, 2, 2, 1, 2, 10, 4, 1, 1,
	1,
}

var goals = []string{
	"Find a co-founder", "Raise investment", "Hire talent", "Collaborate on a project", "Learn from founders",
	"Share my journey",
}

var stages = []string{"Idea", "Pre-seed", "Seed", "Series A", "Series B+", "Bootstrapped"}

var teamTitles = []string{
	"Founder", "Co-founder", "CEO", "CTO", "COO", "CFO", "CPO", "CMO", "Head of Engineering", "Head of Product",
	"Head of Growth", "Head of Design", "Engineer", "Designer", "Product manager", "Advisor",
}

func seedEmail(username string) string {
	return SeedEmailPrefix + username + SeedEmailDomain
}
