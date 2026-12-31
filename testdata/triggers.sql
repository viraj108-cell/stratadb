CREATE TABLE acct(id INTEGER PRIMARY KEY, owner TEXT, bal INTEGER)

CREATE TABLE audit(seq INTEGER PRIMARY KEY, what TEXT, acct INTEGER, oldbal INTEGER, newbal INTEGER)

CREATE TRIGGER acct_ins AFTER INSERT ON acct BEGIN INSERT INTO audit(what, acct, newbal) VALUES ('ins', new.id, new.bal); END

CREATE TRIGGER acct_upd AFTER UPDATE OF bal ON acct WHEN new.bal <> old.bal BEGIN INSERT INTO audit(what, acct, oldbal, newbal) VALUES ('upd', old.id, old.bal, new.bal); END

CREATE TRIGGER acct_del BEFORE DELETE ON acct BEGIN INSERT INTO audit(what, acct, oldbal) VALUES ('del', old.id, old.bal); END

-- error
CREATE TRIGGER acct_ins AFTER INSERT ON acct BEGIN SELECT 1; END

CREATE TRIGGER IF NOT EXISTS acct_ins AFTER INSERT ON acct BEGIN SELECT 1; END

INSERT INTO acct(owner, bal) VALUES ('ann', 100), ('bob', 50), ('cy', 0)

UPDATE acct SET bal = bal + 10 WHERE bal > 0

UPDATE acct SET owner = 'bobby' WHERE id = 2

UPDATE acct SET bal = bal WHERE id = 1

DELETE FROM acct WHERE owner = 'cy'

-- query
SELECT what, acct, oldbal, newbal FROM audit ORDER BY seq

-- error
CREATE TRIGGER bad BEFORE INSERT ON nosuch BEGIN SELECT 1; END

-- error
SELECT RAISE(ABORT, 'outside a trigger')

CREATE TABLE guard(x INTEGER)

CREATE TRIGGER no_neg BEFORE INSERT ON guard WHEN new.x < 0 BEGIN SELECT RAISE(ABORT, 'negative'); END

CREATE TRIGGER skip_big BEFORE INSERT ON guard WHEN new.x > 100 BEGIN SELECT RAISE(IGNORE); END

INSERT INTO guard VALUES (1), (500), (2)

-- error
INSERT INTO guard VALUES (3), (-1)

-- query
SELECT x FROM guard ORDER BY x

CREATE TABLE a(x INTEGER)

CREATE TABLE b(x INTEGER)

CREATE TABLE c(x INTEGER)

CREATE TRIGGER a_to_b AFTER INSERT ON a BEGIN INSERT INTO b VALUES (new.x * 10); END

CREATE TRIGGER b_to_c AFTER INSERT ON b BEGIN INSERT INTO c VALUES (new.x + 1); END

CREATE TRIGGER a_self AFTER INSERT ON a BEGIN INSERT INTO a VALUES (new.x + 1000); END

INSERT INTO a VALUES (1), (2)

-- query
SELECT x FROM a ORDER BY x

-- query
SELECT x FROM b ORDER BY x

-- query
SELECT x FROM c ORDER BY x

CREATE TABLE ord(msg TEXT)

CREATE TABLE src(x INTEGER)

CREATE TRIGGER first_made AFTER INSERT ON src BEGIN INSERT INTO ord VALUES ('first ' || new.x); END

CREATE TRIGGER second_made AFTER INSERT ON src BEGIN INSERT INTO ord VALUES ('second ' || new.x); END

INSERT INTO src VALUES (7)

-- query
SELECT rowid, msg FROM ord ORDER BY rowid

CREATE TABLE ids(id INTEGER PRIMARY KEY, v TEXT)

CREATE TABLE seen(note TEXT)

CREATE TRIGGER ids_before BEFORE INSERT ON ids BEGIN INSERT INTO seen VALUES ('before rowid=' || coalesce(new.rowid, 'null') || ' id=' || coalesce(new.id, 'null')); END

CREATE TRIGGER ids_after AFTER INSERT ON ids BEGIN INSERT INTO seen VALUES ('after rowid=' || new.rowid || ' id=' || new.id); END

INSERT INTO ids(v) VALUES ('auto')

INSERT INTO ids(id, v) VALUES (42, 'explicit')

-- query
SELECT note FROM seen ORDER BY rowid

CREATE TABLE people(id INTEGER PRIMARY KEY, name TEXT, dept TEXT)

CREATE VIEW sales AS SELECT id, name FROM people WHERE dept = 'sales'

-- error
INSERT INTO sales VALUES (1, 'x')

CREATE TRIGGER sales_ins INSTEAD OF INSERT ON sales BEGIN INSERT INTO people VALUES (new.id, upper(new.name), 'sales'); END

CREATE TRIGGER sales_upd INSTEAD OF UPDATE ON sales BEGIN UPDATE people SET name = new.name WHERE id = old.id; END

CREATE TRIGGER sales_del INSTEAD OF DELETE ON sales BEGIN DELETE FROM people WHERE id = old.id; END

INSERT INTO people VALUES (10, 'eng person', 'eng')

INSERT INTO sales VALUES (1, 'sam'), (2, 'sue'), (3, 'sid')

UPDATE sales SET name = 'SUSAN' WHERE id = 2

DELETE FROM sales WHERE name = 'SID'

-- query
SELECT id, name, dept FROM people ORDER BY id

-- error
CREATE TRIGGER bad_view BEFORE INSERT ON sales BEGIN SELECT 1; END

-- error
CREATE TRIGGER bad_table INSTEAD OF INSERT ON people BEGIN SELECT 1; END

CREATE TABLE qual(x INTEGER)

CREATE TRIGGER unq AFTER INSERT ON qual BEGIN INSERT INTO log2 VALUES (x); END

CREATE TABLE log2(y INTEGER)

-- error
INSERT INTO qual VALUES (1)

DROP TRIGGER unq

DROP TRIGGER acct_upd

-- error
DROP TRIGGER acct_upd

DROP TRIGGER IF EXISTS acct_upd

UPDATE acct SET bal = 999 WHERE id = 1

-- query
SELECT count(*) FROM audit WHERE what = 'upd'

DROP TABLE acct

CREATE TABLE acct(id INTEGER PRIMARY KEY, owner TEXT, bal INTEGER)

INSERT INTO acct VALUES (1, 'new', 5)

-- query
SELECT count(*) FROM audit WHERE what = 'ins' AND acct = 1 AND newbal = 5

CREATE TABLE cnt(n INTEGER)

INSERT INTO cnt VALUES (0)

CREATE TABLE items(x INTEGER)

CREATE TRIGGER items_cnt AFTER INSERT ON items BEGIN UPDATE cnt SET n = n + new.x; END

CREATE TRIGGER items_cnt_del AFTER DELETE ON items BEGIN UPDATE cnt SET n = n - old.x; END

INSERT INTO items SELECT value FROM (SELECT 1 AS value UNION ALL SELECT 2 UNION ALL SELECT 3 UNION ALL SELECT 4)

DELETE FROM items WHERE x % 2 = 0

-- query
SELECT n FROM cnt

BEGIN

INSERT INTO items VALUES (100)

CREATE TRIGGER items_stop BEFORE INSERT ON items WHEN new.x = 13 BEGIN SELECT RAISE(ROLLBACK, 'unlucky'); END

-- error
INSERT INTO items VALUES (13)

-- query
SELECT n FROM cnt

-- query
SELECT count(*) FROM items WHERE x = 100
