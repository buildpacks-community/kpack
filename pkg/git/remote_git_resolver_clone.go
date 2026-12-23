package git

import (
	"errors"
	"fmt"
	"regexp"
	"strings"

	v5transport "github.com/go-git/go-git/v5/plumbing/transport"
	v5http "github.com/go-git/go-git/v5/plumbing/transport/http"
	v5ssh "github.com/go-git/go-git/v5/plumbing/transport/ssh"
	gogit "github.com/go-git/go-git/v6"
	gogitconfig "github.com/go-git/go-git/v6/config"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/client"
	"github.com/go-git/go-git/v6/plumbing/protocol/packp"
	v6http "github.com/go-git/go-git/v6/plumbing/transport/http"
	v6ssh "github.com/go-git/go-git/v6/plumbing/transport/ssh"
	"github.com/go-git/go-git/v6/storage/memory"

	corev1alpha1 "github.com/pivotal/kpack/pkg/apis/core/v1alpha1"
)

const commitSHARegex = `^[a-f0-9]{40}$`

var commitSHAValidator = regexp.MustCompile(commitSHARegex)

func (r *remoteGitResolver) ResolveByCloning(auth v5transport.AuthMethod, sourceConfig corev1alpha1.SourceConfig) (corev1alpha1.ResolvedSourceConfig, error) {
	emptyResult := corev1alpha1.ResolvedSourceConfig{
		Git: &corev1alpha1.ResolvedGitSource{
			URL:                  sourceConfig.Git.URL,
			Revision:             sourceConfig.Git.Revision,
			Type:                 corev1alpha1.Unknown,
			SubPath:              sourceConfig.SubPath,
			InitializeSubmodules: sourceConfig.Git.InitializeSubmodules,
		},
	}

	clientOpts, err := toV6ClientOptions(auth)
	if err != nil {
		return emptyResult, err
	}

	// git init --bare
	repository, err := gogit.Init(memory.NewStorage())
	if err != nil {
		return emptyResult, fmt.Errorf("initializing repository: %w", err)
	}

	_, err = repository.CreateRemote(&gogitconfig.RemoteConfig{
		Name: defaultRemote,
		URLs: []string{sourceConfig.Git.URL},
	})
	if err != nil {
		return emptyResult, fmt.Errorf("creating remote: %w", err)
	}

	input := fetchResolverInput{
		repository: repository,
		clientOpts: clientOpts,
		revision:   sourceConfig.Git.Revision,
	}
	var output *fetchResolverOutput
	errs := []error{}

	for _, resolver := range relevantFetchResolversFor(sourceConfig.Git.Revision) {
		output, err = resolver(input)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if output != nil {
			errs = nil
			break
		}
	}

	err = errors.Join(errs...)
	if err != nil {
		return emptyResult, fmt.Errorf("revision \"%s\": unable to fetch references for repository: %w", sourceConfig.Git.Revision, err)
	}

	return corev1alpha1.ResolvedSourceConfig{
		Git: &corev1alpha1.ResolvedGitSource{
			URL:                  sourceConfig.Git.URL,
			Revision:             output.hash.String(),
			Tree:                 hashOfSubpath(sourceConfig.SubPath, output.hash, repository),
			Type:                 output.kind,
			SubPath:              sourceConfig.SubPath,
			InitializeSubmodules: sourceConfig.Git.InitializeSubmodules,
		},
	}, nil
}

func hashOfSubpath(subPath string, hash plumbing.Hash, repository *gogit.Repository) string {
	path := strings.Trim(subPath, "/")
	if path == "" {
		return ""
	}

	// If the object is an annotated tag, first resolve to the commit it points
	// to.
	tag, err := repository.TagObject(hash)
	if err == nil {
		hash = tag.Target
	}

	commit, err := repository.CommitObject(hash)
	if err != nil {
		return ""
	}

	treeObject, err := commit.Tree()
	if err != nil {
		return ""
	}

	entry, err := treeObject.FindEntry(path)
	if err != nil {
		return ""
	}

	return entry.Hash.String()

}

func toV6ClientOptions(auth v5transport.AuthMethod) ([]client.Option, error) {
	switch a := auth.(type) {
	case nil:
		return nil, nil
	case *v5http.BasicAuth:
		return []client.Option{
			client.WithHTTPAuth(&v6http.BasicAuth{
				Username: a.Username,
				Password: a.Password,
			}),
		}, nil
	case *v5ssh.PublicKeys:
		return []client.Option{
			client.WithSSHAuth(&v6ssh.PublicKeys{
				User:   a.User,
				Signer: a.Signer,
				HostKeyCallbackHelper: v6ssh.HostKeyCallbackHelper{
					HostKeyCallback: a.HostKeyCallback,
				},
			}),
		}, nil
	default:
		return nil, fmt.Errorf("unsupported git auth method: %T", auth)
	}
}

type fetchResolverInput struct {
	repository *gogit.Repository
	clientOpts []client.Option
	revision   string
}
type fetchResolverOutput struct {
	reference *plumbing.Reference
	hash      plumbing.Hash
	kind      corev1alpha1.GitSourceKind
}

type fetchResolver func(fetchResolverInput) (*fetchResolverOutput, error)

var allFetchResolvers = []fetchResolver{resolveBranch, resolveTag, resolveRevision, looksLikeACommit}

func relevantFetchResolversFor(revision string) []fetchResolver {
	if strings.HasPrefix(revision, "refs/heads/") {
		return []fetchResolver{resolveBranch}
	}

	if strings.HasPrefix(revision, "refs/tags/") {
		return []fetchResolver{resolveTag}
	}

	if commitSHAValidator.MatchString(revision) {
		return []fetchResolver{resolveRevision, looksLikeACommit}
	}

	return allFetchResolvers
}

func resolveBranch(input fetchResolverInput) (*fetchResolverOutput, error) {
	branch := input.revision
	if !strings.HasPrefix(branch, "refs/heads/") {
		branch = "refs/heads/" + branch
	}
	err := input.repository.Fetch(&gogit.FetchOptions{
		RemoteName:    defaultRemote,
		ClientOptions: input.clientOpts,
		RefSpecs: []gogitconfig.RefSpec{
			gogitconfig.RefSpec(branch + ":" + branch),
		},
		Depth:  1,
		Filter: packp.FilterBlobNone(),
	})
	if err != nil {
		return nil, fmt.Errorf("fetching: %w", err)
	}

	hash, err := input.repository.ResolveRevision(plumbing.Revision(branch))
	if err != nil {
		return nil, fmt.Errorf("resolving: %w", err)
	}

	resolvedRef, err := input.repository.Reference(plumbing.ReferenceName(branch), true)
	if err != nil {
		return nil, fmt.Errorf("referencing: %w", err)
	}

	return &fetchResolverOutput{
		reference: resolvedRef,
		hash:      *hash,
		kind:      corev1alpha1.Branch,
	}, nil
}

func resolveTag(input fetchResolverInput) (*fetchResolverOutput, error) {
	tag := strings.TrimPrefix(input.revision, "refs/tags/")
	ref := "refs/tags/" + tag
	err := input.repository.Fetch(&gogit.FetchOptions{
		RemoteName:    defaultRemote,
		ClientOptions: input.clientOpts,
		RefSpecs: []gogitconfig.RefSpec{
			gogitconfig.RefSpec(ref + ":" + ref),
		},
		Depth:  1,
		Filter: packp.FilterBlobNone(),
	})
	if err != nil {
		return nil, fmt.Errorf("fetching: %w", err)
	}

	reference, err := input.repository.Tag(tag)
	if err != nil {
		return nil, fmt.Errorf("tag: %w", err)
	}

	return &fetchResolverOutput{
		reference: reference,
		hash:      reference.Hash(),
		kind:      corev1alpha1.Tag,
	}, nil
}

func resolveRevision(input fetchResolverInput) (*fetchResolverOutput, error) {
	commitHash := input.revision
	err := input.repository.Fetch(&gogit.FetchOptions{
		RemoteName:    defaultRemote,
		ClientOptions: input.clientOpts,
		RefSpecs: []gogitconfig.RefSpec{
			gogitconfig.RefSpec(commitHash + ":refs/heads/reference"),
		},
		Depth:  1,
		Filter: packp.FilterBlobNone(),
	})
	if err != nil {
		return nil, fmt.Errorf("fetching: %w", err)
	}

	reference, err := input.repository.CommitObject(plumbing.NewHash(commitHash))
	if err != nil {
		return nil, fmt.Errorf("lookup: %w", err)
	}

	return &fetchResolverOutput{
		reference: plumbing.NewHashReference(plumbing.ReferenceName(commitHash), reference.Hash),
		hash:      reference.Hash,
		kind:      corev1alpha1.Commit,
	}, nil
}

func looksLikeACommit(input fetchResolverInput) (*fetchResolverOutput, error) {
	revision := input.revision
	if !commitSHAValidator.MatchString(revision) {
		return nil, nil
	}

	hash := plumbing.NewHash(revision)

	return &fetchResolverOutput{
		reference: plumbing.NewHashReference(plumbing.ReferenceName(revision), hash),
		hash:      hash,
		kind:      corev1alpha1.Commit,
	}, nil
}
