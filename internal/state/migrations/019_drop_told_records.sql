-- Agent Mail keeps who was told about which message now (Loop 8). ntm applies
-- this only after its told_records rows were imported there (see ToldImport in
-- schema.go), so no row is dropped before Agent Mail has it.
DROP INDEX IF EXISTS idx_told_records_told_at;
DROP TABLE IF EXISTS told_records;
