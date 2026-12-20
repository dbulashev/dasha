package version

var (
	buildDate   = "BUILD_DATE"   //nolint:gochecknoglobals
	buildNumber = "BUILD_NUMBER" //nolint:gochecknoglobals
)

func GetBuildDate() string {
	return buildDate
}

func GetBuildNumber() string {
	return buildNumber
}

// "dev" when the release ldflags did not stamp the build number.
func Resolved() string {
	if buildNumber == "BUILD_NUMBER" {
		return "dev"
	}

	return buildNumber
}

// "unknown" when the ldflags did not stamp it, as the release Dockerfiles default to.
func ResolvedBuildDate() string {
	if buildDate == "BUILD_DATE" {
		return "unknown"
	}

	return buildDate
}
