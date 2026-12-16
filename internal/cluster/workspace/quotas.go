package workspace

// Storage limits inside a project's storage: limits of the homes, the shared folder and the groups' folders below the project's own, so that one person, group or the shared folder cannot fill it for everybody. The project's limit stays the hard bound; the limits below may add up to more. The fileserver carries them out as XFS quotas (FileserverProjects).

import "math"

// Who may write the project's shared folder ~/dhbw/project (Project.SharedWrite): every member, or only the managers (material handed out). The managers always write.
const (
	SharedWriteAll      = "all"
	SharedWriteManagers = "managers"
)

// Home is a person's home folder in a project as the limits see it: Dir its name below homes/ (gpu.HubUserSlug), Tokens the person's role-provider tokens (for their role).
type Home struct {
	Dir    string
	Tokens []string
}

// AutoHomeGB is the home limit of a project without its own (StorageHomeGB 0): twice the fair share of the project's storage among the homes there are, at least 1 GB, never above the project's storage; 0 = no limit (one home or fewer, or the share reaches the project's storage).
func AutoHomeGB(storageGB, homes int) int {
	if storageGB <= 0 || homes <= 1 {
		return 0
	}
	gb := int(math.Ceil(2 * float64(storageGB) / float64(homes)))
	if gb < 1 {
		gb = 1
	}
	if gb >= storageGB {
		return 0
	}
	return gb
}

// HomeLimitGB is the limit of the members' homes in the project: its own setting, else AutoHomeGB with the number of homes; 0 = none.
func (p Project) HomeLimitGB(homes int) int {
	if p.StorageHomeGB > 0 {
		return min(p.StorageHomeGB, p.StorageGB)
	}
	return AutoHomeGB(p.StorageGB, homes)
}
