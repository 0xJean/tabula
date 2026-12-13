package tabula

func (d *Table[T, K, S]) record() {
	cols := d.definedColumns()
	stmts := make(map[string]string)
	if d.omitDefaultStatements {
		d.registerFixedStatements(stmts)
		d.entry = d.reg.record(Definition{
			Name:       d.name,
			Columns:    cols,
			Statements: stmts,
			Privileges: []DefinedPrivilege{},
		}, false)
		return
	}
	if d.mode.allows(selectOp) {
		stmts["get"] = d.stmt.get
		stmts["count"] = d.stmt.count
		stmts["count_estimate"] = d.stmt.countEst
		stmts["list"] = d.stmt.list
		stmts["exists"] = d.stmt.exists
		if d.stmt.getMany != "" {
			stmts["get_many"] = d.stmt.getMany
		}
		if d.scope >= 0 {
			stmts["unscoped_get"] = d.stmt.unscopedGet
			stmts["unscoped_count"] = d.stmt.unscopedCount
			stmts["unscoped_list"] = d.stmt.unscopedList
			stmts["unscoped_exists"] = d.stmt.unscopedExists
			if d.stmt.unscopedGetMany != "" {
				stmts["unscoped_get_many"] = d.stmt.unscopedGetMany
			}
		}
	}
	if !d.readOnly && d.mode.allows(updateOp) {
		if d.stmt.update != "" {
			stmts["update"] = d.stmt.update
			stmts["update_returning"] = d.stmt.updateRet
		}
		stmts["lock"] = d.stmt.lock
		if d.stmt.lockMany != "" {
			stmts["lock_many"] = d.stmt.lockMany
		}
		if d.scope >= 0 {
			stmts["unscoped_lock"] = d.stmt.unscopedLock
			if d.stmt.unscopedLockMany != "" {
				stmts["unscoped_lock_many"] = d.stmt.unscopedLockMany
			}
		}
	}
	if !d.readOnly && d.mode.allows(insertOp) {
		stmts["insert"] = d.stmt.insert
		if d.stmt.insertRet != "" {
			stmts["insert_returning"] = d.stmt.insertRet
		}
	}
	if d.allowDelete {
		stmts["delete"] = d.stmt.deleteStmt
		if d.scope >= 0 {
			stmts["unscoped_delete"] = d.stmt.unscopedDelete
		}
	}
	d.registerFixedStatements(stmts)
	d.entry = d.reg.record(Definition{
		Name: d.name, Columns: cols, Statements: stmts,
		Privileges: d.derivePrivileges(),
	}, false)
}
