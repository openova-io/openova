-- A sent notice whose mail server said that it could not hand it on yet and
-- tries again. False says only that nobody reported a delay.
ALTER TABLE notices ADD COLUMN waiting boolean NOT NULL DEFAULT false;
