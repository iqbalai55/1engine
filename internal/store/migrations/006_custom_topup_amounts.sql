ALTER TABLE purchases DROP CONSTRAINT IF EXISTS purchases_package_size_check;
ALTER TABLE purchases DROP CONSTRAINT IF EXISTS purchases_amount_idr_check;

ALTER TABLE purchases ADD CONSTRAINT purchases_package_size_check
    CHECK (package_size BETWEEN 0 AND 100);
ALTER TABLE purchases ADD CONSTRAINT purchases_amount_idr_check
    CHECK (amount_idr BETWEEN 18000 AND 18000000);
ALTER TABLE purchases ADD CONSTRAINT purchases_package_amount_check
    CHECK (package_size = 0 OR amount_idr = package_size::bigint * 18000);
