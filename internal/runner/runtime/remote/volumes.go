// Send the volumes of a create to an adapter that mounts them, and map its
// answer to the optional volumes the runtime reports as left out.

package remote

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"google.golang.org/grpc/codes"

	runnerruntime "github.com/n8n-io/sandbox-service/internal/runner/runtime"
	"github.com/n8n-io/sandbox-service/internal/runner/runtime/remote/pb"
	"github.com/n8n-io/sandbox-service/internal/volume"
)

var (
	errVolumeMissing         = errors.New("the adapter does not have the volume")
	errVolumeNotAttached     = errors.New("the adapter did not attach the volume")
	errVolumesAttachedLength = errors.New("the adapter answered with the wrong number of volumes_attached values")
	errVolumesStillMissing   = errors.New("the adapter still lacks volumes")
)

// createVolumes is what one create does with its volumes. Indices are positions
// in CreateOptions.Volumes.
type createVolumes struct {
	volumes []runnerruntime.Volume
	// mountsVolumes is mounts_volumes of the adapter. Without it, nothing is sent
	// and the adapter's volumes_attached is not read.
	mountsVolumes bool
	// sentIndices are the volumes in the request to the adapter, in order.
	sentIndices []int
	// leftOutReasonsByIndex maps the index of each optional volume that is not attached to why.
	leftOutReasonsByIndex map[int]string
}

// planVolumes picks the volumes to send. Without mounts_volumes, or for a
// volume that is not a tar, it refuses a required volume and leaves out an
// optional one.
func (r *Runtime) planVolumes(opts *runnerruntime.CreateOptions) (*createVolumes, error) {
	plan := &createVolumes{mountsVolumes: r.info.Load().GetMountsVolumes()}
	if opts == nil {
		return plan, nil
	}
	plan.volumes = opts.Volumes
	for index, vol := range opts.Volumes {
		switch {
		case !plan.mountsVolumes:
			if !vol.Optional {
				return nil, runnerruntime.ErrVolumesUnsupported
			}
			plan.leaveOut(index, runnerruntime.VolumeLeftOutMount)
		case vol.Kind != volume.KindTar:
			if !vol.Optional {
				return nil, fmt.Errorf("volume %d: the remote runtime attaches %s volumes, not %s: %w", index, volume.KindTar, vol.Kind, runnerruntime.ErrVolumesUnsupported)
			}
			plan.leaveOut(index, runnerruntime.VolumeLeftOutMount)
		default:
			plan.sentIndices = append(plan.sentIndices, index)
		}
	}
	return plan, nil
}

func (plan *createVolumes) leaveOut(index int, reason string) {
	if plan.leftOutReasonsByIndex == nil {
		plan.leftOutReasonsByIndex = map[int]string{}
	}
	plan.leftOutReasonsByIndex[index] = reason
}

func (plan *createVolumes) mounts() []*pb.VolumeMount {
	mounts := make([]*pb.VolumeMount, 0, len(plan.sentIndices))
	for _, index := range plan.sentIndices {
		vol := plan.volumes[index]
		mounts = append(mounts, &pb.VolumeMount{Sha256: vol.SHA256, MountPath: vol.MountPath, Optional: vol.Optional})
	}
	return mounts
}

// createOnAdapter calls CreateSandbox, and reads which volumes it attached. When
// the adapter answers VOLUMES_MISSING, a required volume that it names fails the
// create. The optional ones it names are left out, and the call repeats without
// them. An answer that names none of the volumes of the request is an error.
func (r *Runtime) createOnAdapter(ctx context.Context, request *pb.CreateSandboxRequest, plan *createVolumes) (*pb.CreateSandboxResponse, error) {
	// Each repeat leaves out at least one volume, so the loop ends after the
	// number of volumes plus one calls. The create budget in ctx ends it sooner.
	for range len(plan.sentIndices) + 1 {
		request.Volumes = plan.mounts()
		response, err := callWithRetry(ctx, r, createAttemptTimeout, r.client.CreateSandbox, request)
		info, isMissing := findErrorInfo(err, codes.FailedPrecondition, volumesMissingCause)
		if !isMissing {
			if err != nil {
				return nil, err
			}
			return response, plan.applyAttached(response.GetVolumesAttached())
		}
		leftOutCount, leaveOutErr := plan.leaveOutMissing(strings.Split(info.GetMetadata()[missingVolumesKey], ","))
		if leaveOutErr != nil {
			return nil, leaveOutErr
		}
		// Digests that the request does not carry can't change the answer.
		if leftOutCount == 0 {
			return nil, fmt.Errorf("%w: %w", errVolumesStillMissing, err)
		}
	}
	return nil, errVolumesStillMissing
}

// leaveOutMissing leaves out the optional volumes of the request whose digest
// is in missingDigests, and returns how many. A required one fails.
func (plan *createVolumes) leaveOutMissing(missingDigests []string) (int, error) {
	var keptIndices []int
	for _, index := range plan.sentIndices {
		vol := plan.volumes[index]
		switch {
		case !slices.Contains(missingDigests, vol.SHA256):
			keptIndices = append(keptIndices, index)
		case !vol.Optional:
			return 0, fmt.Errorf("volume %d (sha256 %s): %w", index, vol.SHA256, errVolumeMissing)
		default:
			plan.leaveOut(index, runnerruntime.VolumeLeftOutDownload)
		}
	}
	leftOutCount := len(plan.sentIndices) - len(keptIndices)
	plan.sentIndices = keptIndices
	return leftOutCount, nil
}

// applyAttached reads the adapter's answer for the volumes sent: one value each,
// in order, and none when the request carried none. It fails for a required
// volume that is not attached, and leaves out an optional one.
func (plan *createVolumes) applyAttached(attached []bool) error {
	if !plan.mountsVolumes {
		return nil
	}
	if len(attached) != len(plan.sentIndices) {
		return fmt.Errorf("%w: %d values for %d volumes", errVolumesAttachedLength, len(attached), len(plan.sentIndices))
	}
	for position, index := range plan.sentIndices {
		if attached[position] {
			continue
		}
		vol := plan.volumes[index]
		if !vol.Optional {
			return fmt.Errorf("volume %d (sha256 %s): %w", index, vol.SHA256, errVolumeNotAttached)
		}
		plan.leaveOut(index, runnerruntime.VolumeLeftOutMount)
	}
	return nil
}
