package migrations

import (
	"fmt"

	"gorm.io/gorm"
)

const ID0032 = "0032_fork_upstream_quota"

type upstreamQuotaRule0032 struct {
	Allocation *string `gorm:"column:upstream_allocation;type:text"`
}

func (upstreamQuotaRule0032) TableName() string { return "access_key_cost_limit_rules" }

func Up0032(db *gorm.DB) error {
	if err := ValidateRecoverable0032(db); err != nil {
		return err
	}
	if !db.Migrator().HasColumn(&upstreamQuotaRule0032{}, "Allocation") {
		if err := db.Migrator().AddColumn(&upstreamQuotaRule0032{}, "Allocation"); err != nil {
			return err
		}
	}
	return Validate0032(db)
}

func ValidateRecoverable0032(db *gorm.DB) error {
	if !db.Migrator().HasTable(&upstreamQuotaRule0032{}) || !db.Migrator().HasTable("system_settings") {
		return fmt.Errorf("upstream quota requires cost limit rules and system settings")
	}
	return nil
}

func Validate0032(db *gorm.DB) error {
	if err := ValidateRecoverable0032(db); err != nil {
		return err
	}
	if !db.Migrator().HasColumn(&upstreamQuotaRule0032{}, "Allocation") {
		return fmt.Errorf("upstream quota allocation column is missing")
	}
	return nil
}
