-- Session description and verified payout account (v1→v2 port item #5).
--   description          free-text note from the tenant at creation (max 255
--                        characters); returned on the session and added to
--                        the payout bank narration.
--   payout_account_name  the account name the bank returned when the payout
--                        destination was checked at creation; '' when no
--                        live check ran (non-NGN corridor, Hyparrow off or
--                        unreachable).
ALTER TABLE sessions
    ADD COLUMN description TEXT NOT NULL DEFAULT '' CHECK (char_length(description) <= 255),
    ADD COLUMN payout_account_name TEXT NOT NULL DEFAULT '';
