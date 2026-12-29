-- Question queries filter the decision ledger by kind and card; this index
-- keeps pending/answered question reads bounded over the retention window.
CREATE INDEX decisions_questions ON decisions (kind, card_key, recorded_at);
