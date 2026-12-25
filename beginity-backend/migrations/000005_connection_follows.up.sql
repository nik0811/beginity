-- Connected people follow each other. New connections do this when they are
-- accepted; this fills in the follows for connections accepted before the rule.
INSERT INTO follows (follower_id, followee_id)
SELECT sender_id, recipient_id FROM connection_requests WHERE status = 'accepted'
UNION
SELECT recipient_id, sender_id FROM connection_requests WHERE status = 'accepted'
ON CONFLICT DO NOTHING;
