package seed

import "github.com/google/uuid"

// ExpectedPostIDs replays the first-load post generator and returns the
// deterministic post ID for each generator sequence, in order starting at 1.
func ExpectedPostIDs(accounts []Account, pool *Pool, rngSeed uint64) []uuid.UUID {
	g := newRNG(rngSeed + 21)
	idg := newRNG(rngSeed + 22)
	var postPick *WindowPicker
	if pool != nil && len(pool.Posts) > 0 {
		postPick = NewWindowPicker(pool.Posts, PostImageWindow)
	}
	const flushAt = 3000
	batch := make([]pendingPost, 0, flushAt)
	var out []uuid.UUID
	seq := 0
	flush := func() {
		if len(batch) == 0 {
			return
		}
		drainLikesCommentsRNG(accounts, batch, g, idg)
		batch = batch[:0]
	}
	for i, a := range accounts {
		for p := 0; p < a.PostCount; p++ {
			seq++
			topic := pickTopic(g)
			long := g.chance(45)
			_ = postBody(g, a, topic, long)
			_ = a.CreatedAt
			_ = g.between(3, 36)
			id := uuidFrom(idg, seq+1_000_000)
			out = append(out, id)
			if postPick != nil && g.chance(4) {
				_ = postPick.Next()
			}
			likeN, commentN := 0, 0
			if g.chance(35) {
				likeN = g.between(1, 12)
			}
			if g.chance(18) {
				commentN = g.between(1, 4)
			}
			batch = append(batch, pendingPost{Seq: seq, ID: id, Author: i, Topic: topic, LikeN: likeN, CommentN: commentN})
			if len(batch) >= flushAt {
				flush()
			}
		}
	}
	flush()
	return out
}
