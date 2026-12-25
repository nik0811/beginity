package seed

import (
	"fmt"
	"strings"
	"unicode/utf8"
)

func clip(s string, max int) string {
	s = strings.TrimSpace(s)
	if utf8.RuneCountInString(s) <= max {
		return s
	}
	runes := []rune(s)
	return strings.TrimSpace(string(runes[:max]))
}

func slugify(s string) string {
	s = strings.ToLower(s)
	var b strings.Builder
	lastHyphen := false
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
			lastHyphen = false
		default:
			if !lastHyphen && b.Len() > 0 {
				b.WriteByte('-')
				lastHyphen = true
			}
		}
	}
	out := strings.Trim(b.String(), "-")
	if len(out) < 3 {
		out = out + "hq"
	}
	if len(out) > 40 {
		out = strings.Trim(out[:40], "-")
	}
	if !slugRe.MatchString(out) {
		out = "co" + out
		if len(out) > 40 {
			out = out[:40]
		}
		out = strings.Trim(out, "-")
	}
	return out
}

func usernameFrom(first, last string, n int, taken map[string]bool) string {
	base := sanitizeUser(first + last)
	if len(base) > 14 {
		base = base[:14]
	}
	if len(base) < 3 {
		base = "user" + base
	}
	cand := base
	i := n
	for taken[cand] || reservedUsernames[cand] || !usernameRe.MatchString(cand) {
		suffix := fmt.Sprintf("%d", i)
		keep := 20 - len(suffix)
		if keep < 3 {
			keep = 3
		}
		stem := base
		if len(stem) > keep {
			stem = stem[:keep]
		}
		cand = stem + suffix
		i++
	}
	taken[cand] = true
	return cand
}

func sanitizeUser(s string) string {
	s = strings.ToLower(s)
	var b strings.Builder
	for _, r := range s {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func uniqueDisplay(first, last string, n int, taken map[string]bool) string {
	name := clip(first+" "+last, 60)
	if !taken[strings.ToLower(name)] && utf8.RuneCountInString(name) >= 2 {
		taken[strings.ToLower(name)] = true
		return name
	}
	for i := 0; i < 50; i++ {
		mid := string(rune('A' + (n+i)%26))
		cand := clip(fmt.Sprintf("%s %s. %s", first, mid, last), 60)
		if !taken[strings.ToLower(cand)] {
			taken[strings.ToLower(cand)] = true
			return cand
		}
	}
	cand := clip(fmt.Sprintf("%s %s %d", first, last, n), 60)
	taken[strings.ToLower(cand)] = true
	return cand
}

func companyName(g *rng, domain string, n int) string {
	prefixes := []string{"North", "Bright", "Lattice", "Harbor", "Cedar", "Apex", "Nimbus", "Forge", "Pixel", "Orbit", "Sable", "Kinetic", "Lumen", "Vector", "Pinnacle", "Summit", "Copper", "Maple", "River", "Stone"}
	suffixes := map[string][]string{
		"AI":              {"Mind", "Models", "Labs", "Intelligence", "Neural"},
		"SaaS":            {"Cloud", "Stack", "Works", "HQ", "Flow"},
		"Fintech":         {"Pay", "Ledger", "Capital", "Mint", "Clear"},
		"Healthtech":      {"Health", "Care", "Clinic", "Pulse", "Well"},
		"Edtech":          {"Learn", "Campus", "Tutor", "Academy", "Path"},
		"E-commerce":      {"Cart", "Market", "Shop", "Goods", "Lane"},
		"Marketplaces":    {"Exchange", "Bazaar", "Hub", "Mart", "Trade"},
		"Climate":         {"Grid", "Earth", "Watt", "Grove", "Air"},
		"Developer tools": {"Kit", "CI", "Repo", "Build", "SDK"},
		"Cybersecurity":   {"Shield", "Vault", "Lock", "Guard", "Trace"},
		"Robotics":        {"Bots", "Arm", "Motion", "Drive", "Cell"},
		"Deeptech":        {"Atom", "Labs", "Forge", "Core", "Field"},
	}
	suf := suffixes[domain]
	if len(suf) == 0 {
		suf = []string{"Labs", "Works", "HQ"}
	}
	return fmt.Sprintf("%s%s %d", g.pick(prefixes), g.pick(suf), n%97+1)
}

func headlineFor(g *rng, member, domain, company, city string) string {
	cityShort := city
	if i := strings.Index(city, ","); i > 0 {
		cityShort = city[:i]
	}
	var h string
	switch member {
	case "Investor":
		h = fmt.Sprintf("Investor in %s companies · %s", domain, cityShort)
	case "Builder":
		h = fmt.Sprintf("%s engineer at %s · %s", domain, company, cityShort)
	case "Creator":
		h = fmt.Sprintf("Writing about %s and shipping in public · %s", domain, cityShort)
	case "Executive":
		h = fmt.Sprintf("Operator scaling %s at %s", domain, company)
	case "Aspiring Founder":
		h = fmt.Sprintf("Building a first %s product from %s", domain, cityShort)
	case "Other":
		h = fmt.Sprintf("%s specialist working with founders in %s", domain, cityShort)
	default:
		roles := []string{"Founder", "Co-founder", "CEO"}
		h = fmt.Sprintf("%s of %s · %s · %s", g.pick(roles), company, domain, cityShort)
	}
	return clip(h, 100)
}

func bioFor(g *rng, a Account) string {
	openers := []string{
		fmt.Sprintf("I work on %s from %s.", a.Domain, a.Location),
		fmt.Sprintf("%s, based in %s, spending most weeks on %s.", a.DisplayName, a.Location, a.Domain),
		fmt.Sprintf("Previously shipped products in %s; now focused on %s.", g.pick(domains), a.Domain),
	}
	mids := []string{
		"I care about short feedback loops, honest metrics, and teams that write decisions down.",
		"Most of my notes are about hiring slowly, pricing clearly, and keeping the product smaller than the roadmap.",
		"Happy to talk about customer interviews, model evaluation, and the messy middle of a seed-stage company.",
		"I share what actually happened: the launch that slipped, the channel that worked, the hire that changed the pace.",
	}
	ends := []string{
		fmt.Sprintf("Currently: %s.", a.Headline),
		fmt.Sprintf("If you are building in %s, I read every thoughtful note.", a.Domain),
		"Open to founder conversations that start with a real problem, not a pitch deck.",
	}
	bio := g.pick(openers) + " " + g.pick(mids) + " " + g.pick(ends) + fmt.Sprintf(" Profile %s.", a.Username)
	return clip(bio, 2000)
}

func experienceFor(g *rng, a Account) string {
	years := g.between(3, 16)
	prev := g.pick(domains)
	text := fmt.Sprintf("%d years across %s and %s. Led a team of %d. Shipped %s in %s. Recent work: customer discovery, a pricing rewrite, and a hiring loop that scores work samples instead of resumes. Based in %s.",
		years, prev, a.Domain, g.between(2, 18), a.Domain, a.Location, a.Location)
	return clip(text, 2000)
}

func skillsFor(g *rng, domain, member string) []string {
	base := g.pickN(skills, g.between(4, 8))
	switch domain {
	case "AI":
		base = appendUnique(base, "AI and machine learning", "Data science")
	case "Cybersecurity":
		base = appendUnique(base, "Cybersecurity", "Cloud")
	case "Developer tools":
		base = appendUnique(base, "Software engineering", "DevOps")
	case "Fintech":
		base = appendUnique(base, "Finance", "Backend")
	}
	if member == "Investor" {
		base = appendUnique(base, "Fundraising", "Finance")
	}
	if member == "Founder" {
		base = appendUnique(base, "Leadership", "Go-to-market")
	}
	if len(base) > 20 {
		base = base[:20]
	}
	return base
}

func interestsFor(g *rng, domain string) []string {
	base := g.pickN(interests, g.between(3, 7))
	mapped := domain
	if domain == "Marketplaces" {
		mapped = "Marketplaces"
	}
	if domain == "Developer tools" {
		mapped = "Developer tools"
	}
	base = appendUnique(base, mapped)
	if len(base) > 20 {
		base = base[:20]
	}
	return base
}

func goalsFor(g *rng, member string) []string {
	n := g.between(2, 4)
	out := g.pickN(goals, n)
	switch member {
	case "Founder":
		out = appendUnique(out, "Raise investment", "Hire talent")
	case "Investor":
		out = appendUnique(out, "Learn from founders")
	case "Aspiring Founder":
		out = appendUnique(out, "Find a co-founder")
	}
	if len(out) > 10 {
		out = out[:10]
	}
	return out
}

func appendUnique(ss []string, add ...string) []string {
	seen := map[string]bool{}
	for _, s := range ss {
		seen[s] = true
	}
	for _, s := range add {
		if !seen[s] {
			ss = append(ss, s)
			seen[s] = true
		}
	}
	return ss
}

func pickTopic(g *rng) string {
	return topics[g.weighted(topicWeights)]
}

func postCount(g *rng) int {
	if g.chance(4) {
		return g.between(81, 140) // smaller more-active set
	}
	return g.between(20, 80)
}

func postBody(g *rng, a Account, topic string, long bool) string {
	lesson := lessonFor(g, a, topic)
	if !long {
		body := lesson.short
		if utf8.RuneCountInString(body) < 1 {
			body = "A short note from this week's work: measure the thing you claim to improve."
		}
		return clip(body, 3000)
	}
	var b strings.Builder
	b.WriteString(lesson.longLead)
	b.WriteString("\n\n")
	b.WriteString(lesson.example)
	b.WriteString("\n\n")
	b.WriteString(lesson.takeaway)
	b.WriteString(fmt.Sprintf("\n\n— %s, %s", a.DisplayName, a.Location))
	body := b.String()
	// Stretch some long posts toward the 3000-character ceiling without going over.
	if g.chance(18) {
		extra := lesson.example + " " + lesson.takeaway
		for utf8.RuneCountInString(body) < 2400 && utf8.RuneCountInString(body+"\n\n"+extra) <= 3000 {
			body += "\n\n" + extra
		}
	}
	return clip(body, 3000)
}

type lesson struct {
	short, longLead, example, takeaway string
}

func lessonFor(g *rng, a Account, topic string) lesson {
	metric := []string{"activation", "week-2 retention", "sales cycle", "gross margin", "support tickets", "eval pass rate"}
	n := g.between(8, 46)
	m := g.pick(metric)
	company := a.Company
	switch topic {
	case "AI":
		return lesson{
			short:    fmt.Sprintf("We stopped shipping model changes on vibe. A 40-prompt eval set caught a %d%% drop in %s before customers did. If you cannot name the failure, you cannot ship the model.", n, m),
			longLead: fmt.Sprintf("A practical note on evaluating models at %s. We used to treat a nicer demo as progress. That hid regressions in the cases customers actually hit.", company),
			example:  fmt.Sprintf("Last month a prompt tweak lifted the demo and dropped our eval pass rate by %d points. The misses were refund questions and mixed-language tickets, not the tidy examples in the notebook. We froze the change, added those tickets to the eval set, and only then compared latency and cost.", n),
			takeaway: "Keep a frozen eval set from real work, score every candidate against it, and write down the failure you refuse to ship. A model that wins the demo and loses the eval is not ready.",
		}
	case "SaaS":
		return lesson{
			short:    fmt.Sprintf("Our SaaS trial converted better after we removed two setup steps. Time-to-first-value fell from %d minutes to under 10, and %s moved with it.", n, m),
			longLead: fmt.Sprintf("SaaS onboarding at %s was a tour of features. Customers wanted one completed job.", company),
			example:  fmt.Sprintf("We watched 12 trials. Most people never reached the first successful export. Cutting the empty-state checklist and importing a sample workspace raised completed setups by %d%% in two weeks.", n),
			takeaway: "Measure the first successful job, not the number of screens. Every extra field in setup is a place a trial goes quiet.",
		}
	case "Fundraising":
		return lesson{
			short:    fmt.Sprintf("Investors asked for %s, not a bigger TAM slide. We rebuilt the memo around one cohort and the round got simpler.", m),
			longLead: "A fundraising mistake I will not repeat: pitching the market before the evidence.",
			example:  "In the first meetings we led with a wide market and a product tour. The useful questions were about retention, payback, and why this team. After we put a single cohort chart on page two, follow-up meetings doubled. We still heard no, but the nos were specific.",
			takeaway: "Bring the metric that would change your own mind. If you cannot explain churn in one sentence, you are not ready to raise on a story.",
		}
	case "Hiring":
		return lesson{
			short:    "We replaced the culture-fit chat with a paid work sample. Time-to-hire rose by a few days and early attrition fell. Score the work, not the conversation.",
			longLead: fmt.Sprintf("Hiring at %s used to reward people who interviewed well.", company),
			example:  fmt.Sprintf("A candidate with a quiet interview shipped a cleaner work sample than two polished ones. We now send a two-hour task from real backlog, pay for it, and score it with a rubric before the founder call. Offer quality went up; we also stopped wasting %d hours a week on unstructured chats.", n),
			takeaway: "Write the rubric before you meet anyone. If the job is judgment under constraints, test that, then talk.",
		}
	case "Product":
		return lesson{
			short:    fmt.Sprintf("We killed a popular feature request. Support volume on the core flow dropped %d%% because the team finally had time to fix %s.", n, m),
			longLead: "Product work is mostly deciding what not to ship.",
			example:  "A vocal customer asked for a dashboard. Interviews showed they actually needed a weekly email with three numbers. We shipped the email in four days. Usage of the core flow rose, and the dashboard request disappeared from the next five calls.",
			takeaway: "Translate requests into the job behind them. A smaller product that finishes the job beats a crowded one that photographs well.",
		}
	case "Engineering":
		return lesson{
			short:    "We split a hot table instead of adding cache layers. p95 dropped and on-call slept. Measure the query before you invent infrastructure.",
			longLead: fmt.Sprintf("An engineering tradeoff at %s: cache versus schema.", company),
			example:  fmt.Sprintf("Feed reads were scanning a wide posts table with three optional joins. A cache hid the pain until a deploy flushed it. We added a covering index and stopped selecting unused columns. p95 fell by %d%% without a new service.", n),
			takeaway: "Read the query plan. New infrastructure is sometimes a delay of the real fix.",
		}
	case "Launch":
		return lesson{
			short:    "Launch day is a support day. We staffed chat, froze deploys, and wrote the three failure replies in advance. Signups held because nobody waited overnight.",
			longLead: "A launch lesson: the announcement is the easy part.",
			example:  fmt.Sprintf("Our last launch brought %d times the usual traffic and a bug in invite emails. Because two people were on support with a canned diagnosis, we patched in an hour and posted a plain update. The thread stayed about the product, not the silence.", n%9+2),
			takeaway: "Prepare the failure path. Customers forgive a bug faster than they forgive a missing reply.",
		}
	default:
		return lesson{
			short:    fmt.Sprintf("A %s lesson from %s: we changed one step in the workflow, watched %s for two weeks, and kept only what moved.", topic, company, m),
			longLead: fmt.Sprintf("Notes on %s from the last cycle at %s.", topic, company),
			example:  fmt.Sprintf("We wrote the hypothesis, the metric, and the stop rule before the experiment. After %d days the result was smaller than the debate, which was useful: we shipped the cheap version and moved on.", n),
			takeaway: "Name the metric and the stop rule first. Most startup arguments shrink once the measurement is agreed.",
		}
	}
}

func commentBody(g *rng, topic string) string {
	opts := []string{
		"This matches what we saw. The useful part is the stop rule, not the anecdote.",
		"We tried the opposite and paid for it in support load. Saving this.",
		fmt.Sprintf("Curious how you scored %s week to week. We still argue about the denominator.", topic),
		"The work-sample point is right. Interviews hid two weak hires for us last year.",
		"Clear takeaway. We are adding the failure cases to our eval set this week.",
	}
	return clip(g.pick(opts), 1000)
}

func founderPosts() []struct{ Topic, Body string } {
	return []struct{ Topic, Body string }{
		{"Launch", "Beginity is a network for founders, investors, and builders. The unit of the product is the company you are building, not a job title. Profiles carry startups, goals, and the work people want help with."},
		{"Community", "I built Beginity because founder conversations kept getting lost in a general feed. Here the default context is a startup: stage, team, and what you are trying to do this quarter."},
		{"Product", "How Beginity differs from LinkedIn: LinkedIn is a broad professional graph organised around employment history. Beginity is organised around building. You follow people for their startups, posts, and the problems they are solving, not for an open-to-work banner."},
		{"Product", "On LinkedIn the feed rewards career updates and recruiting. On Beginity the feed is for operating lessons: hiring, pricing, model evals, launches, and fundraising notes that another founder can use the same week."},
		{"SaaS", "Beginity matching is for co-founders, early teammates, and investors who already opted into that context. It is not a general candidate search. Both sides say what they want, and the product uses skills, goals, and location rather than a keyword dump."},
		{"Lessons", "A founder profile on Beginity should answer three questions quickly: what you are building, what you need, and what you have learned. That is why startups, opportunities, and posts sit together instead of in separate career tools."},
		{"Community", "Investors on Beginity are here to see companies in motion. A useful investor profile says the stages and domains they actually take meetings for. A useful founder post says what changed since last month."},
		{"Launch", "If you are building, Beginity is the place to keep the public record of that work: the startup page, the team, the updates, and the posts. If you are hiring or raising, say so in goals rather than hoping a recruiter infers it."},
		{"Lessons", "LinkedIn is the right tool for many careers. Beginity is the tool for the narrower job of starting and growing a company with other people who are doing the same. Use both if you need both; they are not the same feed."},
		{"AI", "We will keep Beginity small in the ways that matter: public posts stay about the work, startups stay attached to real members, and the graph is follows plus context, not a scrape of every job you have ever held."},
	}
}

func founderBio() string {
	return "I am the founder of Beginity, a network for founders, investors, and builders. Beginity is built so people can find each other around startups, matching, and operating context rather than a general job feed. I write here about the product, the community, and how Beginity differs from LinkedIn."
}

func founderExperience() string {
	return "Founder of Beginity. Building a professional network organised around companies, not employment history: profiles, startups, posts, follows, and matching for people who are starting or growing a business. Based in Pune, India."
}
