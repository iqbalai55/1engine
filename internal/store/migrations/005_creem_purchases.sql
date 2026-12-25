ALTER TABLE purchases
    ADD COLUMN IF NOT EXISTS payment_method text NOT NULL DEFAULT 'midtrans',
    ADD COLUMN IF NOT EXISTS creem_checkout_id text,
    ADD COLUMN IF NOT EXISTS creem_checkout_url text,
    ADD COLUMN IF NOT EXISTS creem_price_cents integer;

ALTER TABLE purchases DROP CONSTRAINT IF EXISTS purchases_payment_method_check;
ALTER TABLE purchases ADD CONSTRAINT purchases_payment_method_check
    CHECK (payment_method IN ('midtrans','creem'));

ALTER TABLE purchases DROP CONSTRAINT IF EXISTS purchases_creem_price_check;
ALTER TABLE purchases ADD CONSTRAINT purchases_creem_price_check
    CHECK (payment_method = 'midtrans' OR (creem_price_cents IS NOT NULL AND creem_price_cents > 0));

CREATE UNIQUE INDEX IF NOT EXISTS purchases_creem_checkout_id_idx
    ON purchases(creem_checkout_id) WHERE creem_checkout_id IS NOT NULL;

ALTER TABLE payment_observations DROP CONSTRAINT IF EXISTS payment_observations_source_check;
ALTER TABLE payment_observations ADD CONSTRAINT payment_observations_source_check
    CHECK (source IN ('notification','status','creem'));
