select name, password from user where id=?
select name, password from user where id=?
select a from t where id = ?
select * from `products` order by name, shape
select * from products order by name, shape
select ?
select ? from dual
select * from t where id in(?+) and x in(?+)
insert into t values(?+)
insert into t (a,b) values(?+)
replace into t values(?+)
select * from d?users_? where catch? = ?
use ?
select a from t where x=? /*repeat union*/
select a from t where x=? /*repeat union all*/
mysqldump
percona-toolkit
call sp_refresh
select * from t where flag is ? and ok = ? and bad = ?
select ?f, ?, ?, ? from t
select * from t limit ?
select * from t limit ?
select * from t limit ?
select name from user where id = ?deadbeef
update accounts set balance = balance ? ? where id = ?
delete from sessions where expires < ?
select * from t where s = ? and d = ?
select md?_col from t where h = ?
select * from t? join t? on t?id = t?t?_id where t?v between ? and ? order by t?id desc, t?v
select count(*) from orders where created_at >= now() ? interval ? day
select sleep(?)
show /*!? global */ status
select a, b from t where (a, b) in ((?, ?), (?, ?))
insert into t (a) values(?+) on duplicate key update a = a ? ?
